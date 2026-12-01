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

func TestCfireResourceEdgesLeastPrivilege(t *testing.T) {
	dir := t.TempDir()
	cfCode := `package site

import "core:tako"

type Signup struct {
	id:    str ` + "`entity:\"id\" json:\"id\"`" + `
	email: str ` + "`entity:\"index\" json:\"email\"`" + `
}

type EmailReq struct {
	email: str ` + "`json:\"email\"`" + `
}

Signups := tako.entity[Signup]("signups")
Uploads := tako.bucket("uploads")
Jobs    := tako.queue[EmailReq]("jobs")

Web   := tako.service("site")
Home  := tako.page("GET /", handle_home)
Join  := tako.api("POST /api/join", handle_join)
Admin := tako.api("GET /api/admin", handle_admin)

fn save_signup(ctx: tako.Ctx, email: str) -> void! {
	try Signups.put(ctx, Signup{id: email, email: email})
	try Jobs.enqueue(ctx, EmailReq{email: email})
}

fn handle_home(ctx: tako.Ctx, _req: tako.Empty) -> str! {
	// Mentions Signups.put in comment and string literal; neither should emit edges.
	_ = "Signups.put(ctx, x)"
	return "<h1>home</h1>"
}

fn handle_join(ctx: tako.Ctx, req: EmailReq) -> str! {
	try save_signup(ctx, req.email)
	return "ok"
}

fn handle_admin(ctx: tako.Ctx, _req: tako.Empty) -> str! {
	_ = try Signups.list(ctx)
	_ = try Uploads.signed_upload(ctx, "file.png")
	return "ok"
}
`
	if err := os.WriteFile(filepath.Join(dir, "app.cf"), []byte(cfCode), 0o644); err != nil {
		t.Fatal(err)
	}
	tg, err := Analyze(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	got := map[string]bool{}
	for _, e := range tg.Edges {
		key := e.From + "->" + e.ToKind + ":" + e.To + "(" + e.Verb + ")"
		got[key] = true
		if e.From == "Home" {
			t.Fatalf("handler Home does not call any resource, yet got edge %+v", e)
		}
	}
	wants := []string{
		"Join->entity:signups(write)",
		"Join->queue:jobs(publish)",
		"Admin->entity:signups(read)",
		"Admin->bucket:uploads(sign)",
	}
	for _, w := range wants {
		if !got[w] {
			t.Fatalf("missing expected edge %s; got edges=%+v", w, tg.Edges)
		}
	}
}
