package analyzer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCfireParityPrimitivesAndValidation(t *testing.T) {
	t.Run("Valid service multi-domain, webhook, page, ttl entity, and oauth", func(t *testing.T) {
		dir := t.TempDir()
		cfCode := `package storefront

import "core:tako"

type SessionToken struct {
	id:         str ` + "`entity:\"id\" json:\"id\"`" + `
	expires_at: i64 ` + "`entity:\"ttl\" json:\"expires_at\"`" + `
}

type HookRes struct {
	ok: bool ` + "`json:\"ok\"`" + `
}

type HomeReq struct {
	slug: str ` + "`path:\"slug\"`" + `
}

Tokens := tako.entity[SessionToken]("tokens")
Auth := tako.auth("google", tako.AuthOpts{oauth: true})
Web := tako.service("storefront", tako.ServiceOpts{domains: ["dawn.example.com", "dusk.example.com"]})
Site := tako.site("./web")
Home := tako.page("GET /s/{slug}", handle_home, tako.RouteOpts{max_age: 60})
StripeHook := tako.webhook("POST /webhooks/stripe", handle_hook, tako.RouteOpts{idempotent: true})
AdminAPI := tako.api("GET /api/status", handle_status, tako.RouteOpts{sign_in: true, tool: "Check storefront status"})

fn handle_home(ctx: tako.Ctx, req: HomeReq) -> str! {
	return "<html>" + req.slug + "</html>"
}

fn handle_hook(ctx: tako.Ctx, req: tako.WebhookReq) -> void! {
	_ = req.body
}

fn handle_status(ctx: tako.Ctx, req: tako.Empty) -> HookRes! {
	return HookRes{ok: true}
}
`
		if err := os.WriteFile(filepath.Join(dir, "app.cf"), []byte(cfCode), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "web", "templates"), 0o755); err != nil {
			t.Fatal(err)
		}

		tg, err := Analyze(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if len(tg.Services) == 0 || tg.Services[0].Domain != "dawn.example.com" || len(tg.Services[0].Domains) != 2 {
			t.Fatalf("expected multi-domain service, got: %+v", tg.Services)
		}
		var sawTTL, sawOAuth, sawWebhook, sawTool bool
		for _, r := range tg.Resources {
			if r.Kind == "entity" && r.TTLField == "expires_at" {
				sawTTL = true
			}
			if r.Kind == "auth" && r.OAuth {
				sawOAuth = true
			}
		}
		for _, h := range tg.Handlers {
			if h.Kind == "webhook" && h.Route == "POST /webhooks/stripe" && h.Idempotent {
				sawWebhook = true
			}
			if h.Kind == "api" && h.Tool == "Check storefront status" && h.RequiresAuth {
				sawTool = true
			}
		}
		if !sawTTL || !sawOAuth || !sawWebhook || !sawTool {
			t.Fatalf("missing parity flags ttl=%v oauth=%v webhook=%v tool=%v", sawTTL, sawOAuth, sawWebhook, sawTool)
		}
	})

	t.Run("Webhook setting SignIn rejected with tako/webhook-route", func(t *testing.T) {
		dir := t.TempDir()
		badCf := `package badwh

import "core:tako"

Hook := tako.webhook("POST /webhooks/stripe", handle_hook, tako.RouteOpts{sign_in: true})

fn handle_hook(ctx: tako.Ctx, req: tako.WebhookReq) -> void! {}
`
		if err := os.WriteFile(filepath.Join(dir, "app.cf"), []byte(badCf), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Analyze(Config{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "tako/webhook-route") {
			t.Fatalf("expected tako/webhook-route, got: %v", err)
		}
	})
}
