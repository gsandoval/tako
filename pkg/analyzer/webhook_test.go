package analyzer

import (
	"strings"
	"testing"
)

func TestWebhookAnalysisAndAlerts(t *testing.T) {
	t.Run("Valid webhook mounts on app service and works as Alert target", func(t *testing.T) {
		dir := t.TempDir()
		writeModule(t, dir, "whapp", `
var oncall = tako.AlertEmail("ops@example.com")
var StripeWebhook = tako.Webhook("POST /webhooks/stripe", handleStripe, tako.Route{Idempotent: true})
var WebhookErrAlert = tako.Alert(tako.RequestsErroring(StripeWebhook, 0.01), oncall)

func handleStripe(ctx tako.Ctx, req tako.WebhookReq) error { return nil }
`)
		g, err := Analyze(Config{Dir: dir, Env: []string{"GOWORK=off"}})
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if len(g.Handlers) != 1 {
			t.Fatalf("handlers = %d, want 1", len(g.Handlers))
		}
		h := g.Handlers[0]
		if h.Kind != "webhook" || h.Route != "POST /webhooks/stripe" || !h.Idempotent {
			t.Fatalf("unexpected handler: %+v", h)
		}
		var alerts []Resource
		for _, r := range g.Resources {
			if r.Kind == "alert" {
				alerts = append(alerts, r)
			}
		}
		if len(alerts) != 1 || alerts[0].Alert == nil || alerts[0].Alert.SubjectKind != "route" || alerts[0].Alert.SubjectName != "POST /webhooks/stripe" {
			t.Fatalf("unexpected alerts: %+v", alerts)
		}
	})

	t.Run("Forbidden Route options rejected with tako/webhook-route", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  string
		}{
			{"SignIn", "tako.Route{SignIn: true}"},
			{"Private", "tako.Route{Private: true}"},
			{"Tool", `tako.Route{Tool: "not allowed"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeModule(t, dir, "badwh", `
var StripeWebhook = tako.Webhook("POST /webhooks/stripe", handleStripe, `+tc.cfg+`)
func handleStripe(ctx tako.Ctx, req tako.WebhookReq) error { return nil }
`)
				_, err := Analyze(Config{Dir: dir, Env: []string{"GOWORK=off"}})
				if err == nil || !strings.Contains(err.Error(), "tako/webhook-route") {
					t.Fatalf("expected tako/webhook-route for %s, got: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("Reserved prefix and route conflicts rejected on Webhook", func(t *testing.T) {
		dir1 := t.TempDir()
		writeModule(t, dir1, "reswh", `
var Bad = tako.Webhook("POST /_tako/hooks", handleHook)
func handleHook(ctx tako.Ctx, req tako.WebhookReq) error { return nil }
`)
		_, err := Analyze(Config{Dir: dir1, Env: []string{"GOWORK=off"}})
		if err == nil || !strings.Contains(err.Error(), "tako/reserved-prefix") {
			t.Fatalf("expected tako/reserved-prefix, got: %v", err)
		}

		dir2 := t.TempDir()
		writeModule(t, dir2, "confwh", `
type HookReq struct {
	ID string `+"`path:\"id\"`"+`
}
var One = tako.API("POST /hooks/{id}/raw", one)
var Two = tako.Webhook("POST /hooks/stripe/{id}", two)
func one(ctx tako.Ctx, _ HookReq) (string, error) { return "ok", nil }
func two(ctx tako.Ctx, _ tako.WebhookReq) error { return nil }
`)
		_, err = Analyze(Config{Dir: dir2, Env: []string{"GOWORK=off"}})
		if err == nil || !strings.Contains(err.Error(), "tako/route-conflict") {
			t.Fatalf("expected tako/route-conflict, got: %v", err)
		}
	})
}
