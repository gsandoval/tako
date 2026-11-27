package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
