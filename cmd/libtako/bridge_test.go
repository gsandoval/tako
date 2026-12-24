package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/gsandoval/tako/internal/hooks"
	"github.com/gsandoval/tako/internal/secrets"
	"github.com/gsandoval/tako/pkg/runtime"
	tako "github.com/gsandoval/tako"
)

func TestPrepareAndRenderSiteSetBridgeAndNumbers(t *testing.T) {
	t.Cleanup(func() {
		preparedSiteSets.Delete("acme:v1")
		preparedSiteSets.Delete("acme:bad")
	})

	overlay := `{
		"templates/layout.html": "<!doctype html><html><body><header>{{.StoreName}}</header>{{block \"content\" .}}{{end}}</body></html>",
		"templates/home.html": "{{define \"content\"}}<h1>{{.Title}}</h1>{{if eq .ItemCount 0}}<p>empty</p>{{else}}<p>count={{.ItemCount}}</p>{{end}}{{csrf}}{{end}}"
	}`
	res := prepareSiteSetBridge("acme:v1", "", overlay)
	if res != `{"ok":true}` {
		t.Fatalf("prepareSiteSetBridge failed: %s", res)
	}

	// Render with ItemCount=0 (int64 comparison in html/template) & ItemCount=3.
	html0, err := renderSiteSetBridge(context.Background(), "acme:v1", "home.html", true, `{"StoreName":"Acme Drop","Title":"Dawn Patrol","ItemCount":0}`)
	if err != nil {
		t.Fatalf("renderSiteSetBridge: %v", err)
	}
	if !strings.Contains(html0, "<header>Acme Drop</header>") || !strings.Contains(html0, "<p>empty</p>") || !strings.Contains(html0, `name="_csrf"`) {
		t.Fatalf("unexpected rendered HTML: %s", html0)
	}

	html3, err := renderSiteSetBridge(context.Background(), "acme:v1", "home.html", true, `{"StoreName":"Acme Drop","Title":"Dawn Patrol","ItemCount":3}`)
	if err != nil {
		t.Fatalf("renderSiteSetBridge: %v", err)
	}
	if !strings.Contains(html3, "<p>count=3</p>") {
		t.Fatalf("expected integer comparison for count=3, got: %s", html3)
	}

	// Invalid overlay returns structured TemplateErrors JSON and keeps existing acme:v1 intact.
	badOverlay := `{
		"templates/layout.html": "<html>{{block \"content\" .}}{{end}}</html>",
		"templates/broken.html": "{{define \"content\"}}{{.Missing{{end}}"
	}`
	badRes := prepareSiteSetBridge("acme:bad", "", badOverlay)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(badRes), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["ok"] != false || parsed["errors"] == nil {
		t.Fatalf("expected structured errors on invalid template, got: %s", badRes)
	}
	// acme:v1 remains usable.
	if _, err := renderSiteSetBridge(context.Background(), "acme:v1", "home.html", false, `{"ItemCount":2}`); err != nil {
		t.Fatalf("existing prepared set should stay intact: %v", err)
	}
}

func TestBridgeWebhookPageAndBlobHandlers(t *testing.T) {
	mux := http.NewServeMux()
	var gotHost string
	var gotHeader string
	var gotBody []byte

	mountWebhookHandler(mux, "POST /hooks/{provider}", bridgeRouteOpts{Idempotent: true}, func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (int, []byte, string) {
		gotHost = ctxHostBridge(ctxID)
		gotHeader = ctxHeaderBridge(ctxID, "Stripe-Signature")
		gotBody = append([]byte(nil), body...)
		return 200, nil, ""
	})

	mountPageHandler(mux, "GET /store/{slug}", bridgeRouteOpts{CacheSec: 60}, func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (int, []byte, string) {
		return 200, []byte("<!doctype html><html><body>" + ctxHostBridge(ctxID) + "</body></html>"), ""
	})

	mountBlobHandler(mux, "GET /img/{id}", bridgeRouteOpts{CacheSec: 3600}, func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (int, []byte, string) {
		return 200, append([]byte("__tako_blob:image/png\n"), []byte("PNGDATA")...), ""
	})

	// Webhook preserves body, header, normalized host, skips CSRF even with cross-site Origin.
	whReq := httptest.NewRequest(http.MethodPost, "http://dawn.localhost:8080/hooks/stripe", strings.NewReader(`{"evt":"paid"}`))
	whReq.Header.Set("Stripe-Signature", "sig_v1")
	whReq.Header.Set("Origin", "https://stripe.com")
	whRec := httptest.NewRecorder()
	mux.ServeHTTP(whRec, whReq)
	if whRec.Code != http.StatusOK || gotHost != "dawn.localhost" || gotHeader != "sig_v1" || !bytes.Equal(gotBody, []byte(`{"evt":"paid"}`)) {
		t.Fatalf("webhook bridge mismatch: status=%d host=%q sig=%q body=%q", whRec.Code, gotHost, gotHeader, gotBody)
	}

	// Page renders HTML with Cache-Control and normalized Host.
	pgRec := httptest.NewRecorder()
	mux.ServeHTTP(pgRec, httptest.NewRequest(http.MethodGet, "https://store.example.com/store/hero", nil))
	if pgRec.Code != http.StatusOK || !strings.Contains(pgRec.Body.String(), "store.example.com") {
		t.Fatalf("page bridge mismatch: %d %s", pgRec.Code, pgRec.Body.String())
	}

	// Blob emits Content-Type, ETag, and 304 on If-None-Match.
	bRec := httptest.NewRecorder()
	mux.ServeHTTP(bRec, httptest.NewRequest(http.MethodGet, "https://store.example.com/img/logo", nil))
	etag := bRec.Header().Get("ETag")
	if bRec.Code != http.StatusOK || bRec.Header().Get("Content-Type") != "image/png" || etag == "" {
		t.Fatalf("blob bridge mismatch: %d ct=%q etag=%q", bRec.Code, bRec.Header().Get("Content-Type"), etag)
	}
	bReq304 := httptest.NewRequest(http.MethodGet, "https://store.example.com/img/logo", nil)
	bReq304.Header.Set("If-None-Match", etag)
	bRec304 := httptest.NewRecorder()
	mux.ServeHTTP(bRec304, bReq304)
	if bRec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on matching ETag, got %d", bRec304.Code)
	}

	_ = tako.Webhook
}

func TestBridgeEnforcesPolicyRole(t *testing.T) {
	if err := runtime.BootLocal(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	runtime.RegisterRoles("admin")
	preparedSiteSets.Delete("csrf:v1")
	t.Cleanup(func() {
		runtime.RegisterRoles()
		preparedSiteSets.Delete("csrf:v1")
	})

	csrfOverlay := `{
		"templates/layout.html": "<!doctype html><html><body>{{block \"content\" .}}{{end}}</body></html>",
		"templates/form.html": "{{define \"content\"}}<form method=\"POST\">{{csrf}}</form>{{end}}"
	}`
	if res := prepareSiteSetBridge("csrf:v1", "", csrfOverlay); res != `{"ok":true}` {
		t.Fatalf("prepareSiteSetBridge: %s", res)
	}

	sessH := runtime.SessionHandler("google")
	mux := http.NewServeMux()
	mountPageHandler(mux, "GET /admin", bridgeRouteOpts{RequireAuth: true, Policy: "admin"}, func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (int, []byte, string) {
		ctx, _ := getCtx(ctxID)
		out, err := renderSiteSetBridge(ctx, "csrf:v1", "form.html", true, `{}`)
		if err != nil {
			return 500, nil, err.Error()
		}
		return 200, []byte(out), ""
	})
	mountPageHandler(mux, "POST /admin/save", bridgeRouteOpts{RequireAuth: true, Policy: "admin"}, func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (int, []byte, string) {
		return 200, []byte("<!doctype html><html><body>Saved OK</body></html>"), ""
	})

	// 1. Anonymous request -> 401
	anonRec := httptest.NewRecorder()
	mux.ServeHTTP(anonRec, httptest.NewRequest(http.MethodGet, "http://localhost/admin", nil))
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", anonRec.Code)
	}

	signIn := func(devUser string, withAdmin bool) []*http.Cookie {
		form := url.Values{"dev_user": {devUser}, "dev_roles_form": {"1"}}
		if withAdmin {
			form.Add("dev_role", "admin")
		}
		req := httptest.NewRequest(http.MethodPost, "http://localhost/_tako/api/session", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		sessH.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("dev sign-in (%s) status = %d, want 303", devUser, rec.Code)
		}
		return rec.Result().Cookies()
	}

	// 2. Non-admin bob -> 403
	bobReq := httptest.NewRequest(http.MethodGet, "http://localhost/admin", nil)
	for _, c := range signIn("bob", false) {
		bobReq.AddCookie(c)
	}
	bobRec := httptest.NewRecorder()
	mux.ServeHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusForbidden {
		t.Fatalf("non-admin bob status = %d, want 403", bobRec.Code)
	}

	// 3. Admin alice -> 200 with non-empty CSRF token that unlocks POST /admin/save
	aliceCookies := signIn("alice", true)
	aliceReq := httptest.NewRequest(http.MethodGet, "http://localhost/admin", nil)
	for _, c := range aliceCookies {
		aliceReq.AddCookie(c)
	}
	aliceRec := httptest.NewRecorder()
	mux.ServeHTTP(aliceRec, aliceReq)
	body := aliceRec.Body.String()
	const needle = `name="_csrf" value="`
	idx := strings.Index(body, needle)
	if aliceRec.Code != http.StatusOK || idx < 0 {
		t.Fatalf("admin alice status = %d body=%q, want 200 with _csrf input", aliceRec.Code, body)
	}
	rest := body[idx+len(needle):]
	end := strings.IndexByte(rest, '"')
	if end <= 0 {
		t.Fatalf("rendered _csrf value is empty in %q", body)
	}
	csrfVal := rest[:end]

	postForm := url.Values{"_csrf": {csrfVal}}
	postReq := httptest.NewRequest(http.MethodPost, "http://localhost/admin/save", strings.NewReader(postForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range aliceCookies {
		postReq.AddCookie(c)
	}
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK || !strings.Contains(postRec.Body.String(), "Saved OK") {
		t.Fatalf("admin CSRF POST status = %d body=%q, want 200 Saved OK", postRec.Code, postRec.Body.String())
	}
}

func TestBridge500ErrorIsLoggedAndNotOpaqueStatus(t *testing.T) {
	err500 := bridgeHTTPError(http.StatusInternalServerError, "datastore index missing")
	if err500 == nil || err500.Error() != "datastore index missing" {
		t.Fatalf("err500 = %v, want datastore index missing", err500)
	}
	if _, ok := err500.(interface{ HTTPStatus() int }); ok {
		t.Fatalf("500 error should not implement HTTPStatus() so runtime logs underlying cause")
	}

	var logBuf bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLog)

	mux := http.NewServeMux()
	mountPageHandler(mux, "GET /boom", bridgeRouteOpts{}, func(uint64, string, string, string, []byte) (int, []byte, string) {
		return http.StatusInternalServerError, nil, "datastore index missing"
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(logBuf.String(), "datastore index missing") {
		t.Fatalf("expected 500 error message in runtime log, got: %q", logBuf.String())
	}
}

func TestResolveBridgeSecretLazyFetchAndCache(t *testing.T) {
	const name = "TEST_LAZY_BRIDGE_SECRET"
	secrets.Unset(name)
	prev := hooks.AccessSecret
	t.Cleanup(func() {
		hooks.AccessSecret = prev
		secrets.Unset(name)
	})

	calls := 0
	hooks.AccessSecret = func(_ context.Context, n string) (string, error) {
		calls++
		if n == name {
			return "super-secret-value", nil
		}
		return "", os.ErrNotExist
	}

	got, status, err := resolveBridgeSecret(context.Background(), name)
	if err != nil || status != http.StatusOK || got != "super-secret-value" {
		t.Fatalf("first resolve = (%q, %d, %v)", got, status, err)
	}
	got2, status2, err2 := resolveBridgeSecret(context.Background(), name)
	if err2 != nil || status2 != http.StatusOK || got2 != "super-secret-value" {
		t.Fatalf("second resolve = (%q, %d, %v)", got2, status2, err2)
	}
	if calls != 1 {
		t.Fatalf("AccessSecret calls = %d, want 1 (cached in secrets)", calls)
	}

	t.Setenv("TEST_ENV_BRIDGE_SECRET", "env-val")
	gotEnv, statusEnv, errEnv := resolveBridgeSecret(context.Background(), "TEST_ENV_BRIDGE_SECRET")
	if errEnv != nil || statusEnv != http.StatusOK || gotEnv != "env-val" {
		t.Fatalf("env resolve = (%q, %d, %v)", gotEnv, statusEnv, errEnv)
	}
}
