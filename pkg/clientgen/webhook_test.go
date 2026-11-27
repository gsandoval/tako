package clientgen

import (
	"strings"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func TestGenerateSkipsWebhookHandlers(t *testing.T) {
	tg := &analyzer.TypedGraph{
		Graph: &analyzer.AppGraph{
			Handlers: []analyzer.Handler{
				{
					Kind:    "webhook",
					Var:     "shop.StripeWebhook",
					Package: "example.com/shop",
					Service: "shop",
					Route:   "POST /webhooks/stripe",
				},
			},
		},
	}
	src, sum, err := Generate(tg)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if sum.Endpoints != 0 {
		t.Fatalf("Endpoints = %d, want 0 (webhooks must be excluded)", sum.Endpoints)
	}
	if strings.Contains(string(src), "/webhooks/stripe") || strings.Contains(string(src), "StripeWebhook") {
		t.Fatalf("generated client unexpectedly mentions webhook:\n%s", src)
	}
}
