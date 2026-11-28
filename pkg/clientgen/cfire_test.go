package clientgen

import (
	"strings"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func TestGenerateCfire(t *testing.T) {
	tg := &analyzer.TypedGraph{
		Graph: &analyzer.AppGraph{
			Module: "storefront",
			Handlers: []analyzer.Handler{
				{
					Kind:    "api",
					Var:     "CreateCheckout",
					Package: "storefront",
					Route:   "POST /api/checkout",
					ReqRef:  "CheckoutReq",
					ResRef:  "CheckoutRes",
					HasBody: true,
					Pos:     "checkout.cf:56:1",
				},
				{
					Kind:    "api",
					Var:     "GetItem",
					Package: "storefront",
					Route:   "GET /api/items/{id}",
					ReqRef:  "GetItemReq",
					ResRef:  "ItemRes",
					Bindings: []analyzer.Binding{
						{Field: "id", Kind: "path", Name: "id", Type: "str"},
						{Field: "limit", Kind: "query", Name: "limit", Type: "i64"},
					},
					Pos: "items.cf:10:1",
				},
				{
					Kind:    "api",
					Var:     "ServeMedia",
					Package: "storefront",
					Route:   "GET /media/{file}",
					ResBlob: true,
					Bindings: []analyzer.Binding{
						{Field: "file", Kind: "path", Name: "file", Type: "str"},
					},
					Pos: "media.cf:10:1",
				},
				{
					Kind:    "webhook",
					Var:     "StripeWebhook",
					Package: "storefront",
					Route:   "POST /webhooks/stripe",
					Pos:     "webhooks.cf:5:1",
				},
			},
		},
		Dir: t.TempDir(),
		CfireTypes: map[string]analyzer.CfireStruct{
			"storefront.CheckoutReq": {
				Package: "storefront",
				Name:    "CheckoutReq",
				Fields: []analyzer.CfireField{
					{Name: "items", Type: "[]CartLineReq", Tag: `json:"items"`},
					{Name: "attr", Type: "attribution.AttributionContext", Tag: `json:"attribution"`},
					{Name: "note", Type: "str", Tag: `json:"note,omitempty"`},
				},
			},
			"storefront.CartLineReq": {
				Package: "storefront",
				Name:    "CartLineReq",
				Fields: []analyzer.CfireField{
					{Name: "sku", Type: "str", Tag: `json:"sku"`},
					{Name: "qty", Type: "i64", Tag: `json:"qty"`},
				},
			},
			"attribution.AttributionContext": {
				Package: "attribution",
				Name:    "AttributionContext",
				Fields: []analyzer.CfireField{
					{Name: "utm_source", Type: "str", Tag: `json:"utmSource"`},
					{Name: "tags", Type: "map[str]str", Tag: `json:"tags,omitempty"`},
				},
			},
			"storefront.CheckoutRes": {
				Package: "storefront",
				Name:    "CheckoutRes",
				Fields: []analyzer.CfireField{
					{Name: "checkout_url", Type: "str", Tag: `json:"checkoutUrl"`},
				},
			},
			"storefront.ItemRes": {
				Package: "storefront",
				Name:    "ItemRes",
				Fields: []analyzer.CfireField{
					{Name: "ok", Type: "bool", Tag: `json:"ok"`},
				},
			},
		},
	}

	out, sum, err := Generate(tg)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	if sum.Endpoints != 3 {
		t.Fatalf("got %d endpoints, want 3", sum.Endpoints)
	}
	if sum.Types == 0 {
		t.Fatal("expected emitted TS interfaces")
	}
	src := string(out)
	for _, want := range []string{
		"export interface CheckoutReq",
		"export interface AttributionContext",
		"tags?: Record<string, string>;",
		"async createCheckout(req: CheckoutReq): Promise<CheckoutRes>",
		"async getItem(id: string, query?: { limit?: number }): Promise<ItemRes>",
		"async serveMedia(file: string): Promise<Response>",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q in generated TS:\n%s", want, src)
		}
	}
	if strings.Contains(src, "stripeWebhook") {
		t.Errorf("webhook should not be in generated TS")
	}
}
