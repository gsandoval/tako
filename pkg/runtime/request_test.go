package runtime

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tako "github.com/gsandoval/tako"
)

func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"   ":                     "",
		"SubZeroDawnPatrol.COM":   "subzerodawnpatrol.com",
		"DawnPatrol.localhost:8080": "dawnpatrol.localhost",
		" [::1]:8080 ":            "::1",
		"[::1]":                   "::1",
		"127.0.0.1:9000":          "127.0.0.1",
	}
	for raw, want := range cases {
		if got := normalizeHost(raw); got != want {
			t.Errorf("normalizeHost(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRequestHostPopulatedOnHTTPHandlers(t *testing.T) {
	if got := NewCtx(context.Background()).Request().Host; got != "" {
		t.Fatalf("NewCtx Request().Host = %q, want empty", got)
	}

	var apiHost string
	ep := tako.API("GET /host", func(ctx tako.Ctx, _ struct{}) (string, error) {
		apiHost = ctx.Request().Host
		return apiHost, nil
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/host", nil)
	req.Host = "DawnPatrol.Example.COM:8443"
	JSONHandler(ep, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || apiHost != "dawnpatrol.example.com" {
		t.Fatalf("JSONHandler status=%d apiHost=%q", rec.Code, apiHost)
	}

	var blobHost string
	bp := tako.API("GET /media/logo", func(ctx tako.Ctx, _ struct{}) (tako.Blob, error) {
		blobHost = ctx.Request().Host
		return tako.Blob{
			Reader:      bytes.NewReader([]byte("ok")),
			ContentType: "text/plain",
			Size:        2,
		}, nil
	})
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/media/logo", nil)
	req2.Host = "Assets.Example.ORG"
	BlobHandler(bp, nil).ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || blobHost != "assets.example.org" {
		t.Fatalf("BlobHandler status=%d blobHost=%q", rec2.Code, blobHost)
	}

	var pageHost string
	pg := tako.Page("GET /home", func(ctx tako.Ctx, _ struct{}) (tako.HTML, error) {
		pageHost = ctx.Request().Host
		return tako.Redirect("/next")
	})
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/home", nil)
	req3.Host = "Store.Localhost:8080"
	PageHandler(pg, nil).ServeHTTP(rec3, req3)
	if !strings.HasPrefix(rec3.Header().Get("Location"), "/next") || pageHost != "store.localhost" {
		t.Fatalf("PageHandler status=%d loc=%q pageHost=%q", rec3.Code, rec3.Header().Get("Location"), pageHost)
	}
}
