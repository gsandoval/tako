package codegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func TestGenerateCfireParityMountsAndSiteDir(t *testing.T) {
	dir := t.TempDir()
	g := &analyzer.AppGraph{
		Module: "storefront",
		Roles:  []string{"admin"},
		Services: []analyzer.Service{
			{Name: "storefront", Package: "storefront", Profile: "default"},
		},
		Resources: []analyzer.Resource{
			{Kind: "auth", Name: "auth", Package: "storefront", Providers: []string{"google", "email"}, OAuth: true},
			{Kind: "site", Name: "./web", Dir: "./web", Package: "storefront"},
		},
		Handlers: []analyzer.Handler{
			{Kind: "page", Var: "Home", Package: "storefront", Service: "storefront", Route: "GET /", MaxAge: 60},
			{Kind: "webhook", Var: "StripeHook", Package: "storefront", Service: "storefront", Route: "POST /webhooks/stripe", Idempotent: true},
			{Kind: "api", Var: "Img", Package: "storefront", Service: "storefront", Route: "GET /img/{id}", ReqType: "ImgReq", ResBlob: true, Bindings: []analyzer.Binding{{Field: "id", Kind: "path", Name: "id", Type: "str"}}},
			{Kind: "api", Var: "AdminStatus", Package: "storefront", Service: "storefront", Route: "GET /api/status", RequiresAuth: true, Tool: "Get status", ToolSchema: `{"type":"object"}`},
		},
	}

	if _, err := GenerateCfire(g, dir); err != nil {
		t.Fatalf("GenerateCfire: %v", err)
	}
	rawMain, err := os.ReadFile(filepath.Join(dir, ".tako", "gen", "storefront", "main.cf"))
	if err != nil {
		t.Fatal(err)
	}
	mainCf := string(rawMain)
	for _, want := range []string{
		`tako.mount_oauth("google,email")`,
		`tako.mount_site("web"`,
		`tako.mount_page("GET /"`,
		`tako.mount_webhook("POST /webhooks/stripe"`,
		`tako.mount_blob("GET /img/\{id\}"`,
		`tako.mount_json_opts("GET /api/status"`,
		`site_dir: "web"`,
	} {
		if !strings.Contains(mainCf, want) {
			t.Fatalf("main.cf missing %q:\n%s", want, mainCf)
		}
	}

	siteDirBytes, err := os.ReadFile(filepath.Join(dir, ".tako", "gen", "storefront", "site_dir.txt"))
	if err != nil || strings.TrimSpace(string(siteDirBytes)) != "web" {
		t.Fatalf("site_dir.txt = %q, err=%v", string(siteDirBytes), err)
	}
}
