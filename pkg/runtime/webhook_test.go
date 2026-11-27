package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tako "github.com/gsandoval/tako"
)

func TestWebhookHandlerPreservesBodyHeadersAndHost(t *testing.T) {
	var gotBody []byte
	var gotSig string
	var gotHost string
	var gotProvider string
	var gotQuery string

	ep := tako.Webhook("POST /webhooks/{provider}", func(ctx tako.Ctx, req tako.WebhookReq) error {
		gotBody = append([]byte(nil), req.Body...)
		gotSig = req.Headers.Get("Stripe-Signature")
		gotHost = ctx.Request().Host
		gotProvider = req.Params["provider"]
		gotQuery = req.Query.Get("env")
		return nil
	})

	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/{provider}", WebhookHandler(ep, WithPathParams("provider")))

	payload := []byte(`{"id":"evt_123","type":"checkout.session.completed"}`)
	req := httptest.NewRequest(http.MethodPost, "http://shop-one.localhost:8080/webhooks/stripe?env=prod", bytes.NewReader(payload))
	req.Header.Set("Stripe-Signature", "t=1700000000,v1=deadbeef")
	// Cross-site Origin + Cookie must NOT trigger browser CSRF rejection on webhooks.
	req.Header.Set("Origin", "https://api.stripe.com")
	req.Header.Add("Cookie", "_tako_session=unrelated")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("Body = %q, want %q", gotBody, payload)
	}
	if gotSig != "t=1700000000,v1=deadbeef" {
		t.Fatalf("Stripe-Signature = %q, want t=1700000000,v1=deadbeef", gotSig)
	}
	if gotHost != "shop-one.localhost" {
		t.Fatalf("ctx.Request().Host = %q, want shop-one.localhost", gotHost)
	}
	if gotProvider != "stripe" {
		t.Fatalf("Params[provider] = %q, want stripe", gotProvider)
	}
	if gotQuery != "prod" {
		t.Fatalf("Query.Get(env) = %q, want prod", gotQuery)
	}
}

func TestWebhookHandlerBodyLimitAndStatusMapping(t *testing.T) {
	ep := tako.Webhook("POST /webhooks/test", func(ctx tako.Ctx, req tako.WebhookReq) error {
		switch string(req.Body) {
		case "bad-sig":
			return tako.Errorf(http.StatusUnauthorized, "invalid signature")
		case "bad-req":
			return tako.Errorf(http.StatusBadRequest, "malformed event")
		case "boom":
			return errors.New("db connection dropped")
		default:
			return nil
		}
	})
	h := WebhookHandler(ep)

	t.Run("oversized payload returns 413", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), maxWebhookBodyBytes+1)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/test", bytes.NewReader(big))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
	})

	t.Run("exact 2 MiB payload succeeds", func(t *testing.T) {
		exact := bytes.Repeat([]byte("b"), maxWebhookBodyBytes)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/test", bytes.NewReader(exact))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("explicit HTTP status preserved", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want int
		}{
			{"bad-sig", http.StatusUnauthorized},
			{"bad-req", http.StatusBadRequest},
		} {
			req := httptest.NewRequest(http.MethodPost, "/webhooks/test", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("body=%q status = %d, want %d", tc.body, rec.Code, tc.want)
			}
		}
	})

	t.Run("unexpected error returns opaque 500", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/test", strings.NewReader("boom"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		var out map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out["error"] != "internal error" {
			t.Fatalf("error = %q, want opaque internal error", out["error"])
		}
	})
}
