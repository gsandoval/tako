package analyzer

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCfireEntityWireIndexesAndComposites(t *testing.T) {
	tmpDir := t.TempDir()
	cfCode := `package shop

import "ext:tako"

type ProductEntity struct {
	id:             str ` + "`entity:\"id\" json:\"id\"`" + `
	status:         str ` + "`entity:\"index\" json:\"status\"`" + `
	featured_order: i64 ` + "`entity:\"index\" json:\"featuredOrder\"`" + `
	expires_at:     i64 ` + "`entity:\"ttl\" json:\"expiresAt\"`" + `
}

type Fulfillment struct {
	id:                str ` + "`entity:\"id\" json:\"id\"`" + `
	provider:          str ` + "`entity:\"index\" json:\"provider\"`" + `
	provider_order_id: str ` + "`entity:\"index\" json:\"providerOrderId\"`" + `
}

type Order struct {
	id:             str  ` + "`entity:\"id\" json:\"id\"`" + `
	order_status:   str  ` + "`entity:\"index\" json:\"orderStatus\"`" + `
	landing_slug:   str  ` + "`entity:\"index\" json:\"landingSlug\"`" + `
	payment_status: str  ` + "`entity:\"index\" json:\"paymentStatus\"`" + `
	pod_dispatched: bool ` + "`entity:\"index\" json:\"podDispatched\"`" + `
	created_at:     i64  ` + "`entity:\"index\" json:\"createdAt\"`" + `
}

Products := tako.entity[ProductEntity]("products")
Fulfillments := tako.entity[Fulfillment]("fulfillments")
Orders := tako.entity[Order]("orders")

pub HomePage := tako.page("GET /", home)

fn home(ctx: tako.Ctx) -> str! {
	_ = try Products.query().where("status", "=", "active").order_by("featuredOrder").limit(200).all(ctx)
	_ = try Fulfillments.query().where("provider", "=", "printify").where("providerOrderId", "=", str(ctx.req_host().trim())).limit(1).all(ctx)
	_ = try Orders.query().where("podDispatched", "=", false).where("paymentStatus", "=", "paid").limit(100).all(ctx)
	return "ok"
}

pub fn list_orders(ctx: tako.Ctx, status_filter: str, slug_filter: str) -> []Order! {
	mut q: tako.Query[Order] = Orders.query()
	if !status_filter.is_empty() {
		q = q.where("orderStatus", "=", status_filter)
	} else if !slug_filter.is_empty() {
		q = q.where("landingSlug", "=", slug_filter)
	}
	q = q.order_by("-createdAt")
	q = q.limit(50)
	return try q.all(ctx)
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.cf"), []byte(cfCode), 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := Analyze(Config{Dir: tmpDir})
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}

	byKind := map[string]Resource{}
	for _, r := range g.Resources {
		if r.Kind == "entity" {
			byKind[r.Name] = r
		}
	}

	prod := byKind["products"]
	if !reflect.DeepEqual(prod.Indexes, []string{"status", "featuredOrder"}) {
		t.Fatalf("products Indexes = %v, want [status featuredOrder]", prod.Indexes)
	}
	if prod.TTLField != "expiresAt" {
		t.Fatalf("products TTLField = %q, want expiresAt", prod.TTLField)
	}
	if !hasComposite(prod.Composites, []string{"status", "featuredOrder"}) {
		t.Fatalf("products Composites = %v, want [status featuredOrder]", prod.Composites)
	}

	ful := byKind["fulfillments"]
	if !hasComposite(ful.Composites, []string{"provider", "providerOrderId"}) {
		t.Fatalf("fulfillments Composites = %v, want [provider providerOrderId]", ful.Composites)
	}

	ord := byKind["orders"]
	for _, want := range [][]string{
		{"paymentStatus", "podDispatched"},
		{"orderStatus", "-createdAt"},
		{"landingSlug", "-createdAt"},
	} {
		if !hasComposite(ord.Composites, want) {
			t.Fatalf("orders Composites = %v, missing %v", ord.Composites, want)
		}
	}
}

func TestStorefrontCfireCompositesDerived(t *testing.T) {
	sfDir := "/Users/memo/Programming/mechadrop/storefront"
	if _, err := os.Stat(filepath.Join(sfDir, "app.cf")); err != nil {
		t.Skip("mechadrop storefront workspace not present")
	}
	g, err := Analyze(Config{Dir: sfDir})
	if err != nil {
		t.Fatalf("Analyze(storefront) failed: %v", err)
	}
	byName := map[string]Resource{}
	for _, r := range g.Resources {
		if r.Kind == "entity" {
			byName[r.Name] = r
		}
	}
	for _, tc := range []struct {
		kind  string
		tuple []string
	}{
		{"products", []string{"status", "featuredOrder"}},
		{"landing-pages", []string{"status", "sortOrder"}},
		{"fulfillments", []string{"provider", "providerOrderId"}},
		{"orders", []string{"paymentStatus", "podDispatched"}},
		{"orders", []string{"orderStatus", "-createdAt"}},
		{"orders", []string{"landingSlug", "-createdAt"}},
	} {
		r := byName[tc.kind]
		for _, idx := range r.Indexes {
			if strings.Contains(idx, "_") {
				t.Fatalf("%s Index %q leaked snake_case name instead of JSON wire name", tc.kind, idx)
			}
		}
		if !hasComposite(r.Composites, tc.tuple) {
			t.Fatalf("storefront %s Composites = %v, missing %v", tc.kind, r.Composites, tc.tuple)
		}
	}
}

func hasComposite(got [][]string, want []string) bool {
	for _, g := range got {
		if reflect.DeepEqual(g, want) {
			return true
		}
	}
	return false
}
