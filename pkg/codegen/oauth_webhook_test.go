package codegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func TestGenerateEmitsOAuthAndWebhookMounts(t *testing.T) {
	dir := t.TempDir()
	g := &analyzer.AppGraph{
		Module: "example.com/shop",
		Roles:  []string{"admin"},
		Services: []analyzer.Service{
			{Name: "shop", Package: "example.com/shop", Profile: "default"},
		},
		Resources: []analyzer.Resource{
			{Kind: "auth", Name: "auth", Package: "example.com/shop", Providers: []string{"google", "email"}, OAuth: true},
		},
		Handlers: []analyzer.Handler{
			{
				Kind:         "api",
				Var:          "shop.AdminInfo",
				Package:      "example.com/shop",
				Service:      "shop",
				Route:        "GET /api/admin",
				RequiresAuth: true,
				Tool:         "Inspect store",
				ToolSchema:   `{"type":"object"}`,
			},
			{
				Kind:       "webhook",
				Var:        "shop.ProviderHook",
				Package:    "example.com/shop",
				Service:    "shop",
				Route:      "POST /webhooks/{provider}",
				Idempotent: true,
			},
		},
	}

	if _, err := Generate(g, dir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	rawMain, err := os.ReadFile(filepath.Join(dir, ".tako", "gen", "shop", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	mainGo := string(rawMain)
	if !strings.Contains(mainGo, `runtime.MountOAuth(takoMux, "google", "email")`) {
		t.Fatalf("expected MountOAuth in main.go:\n%s", mainGo)
	}
	if !strings.Contains(mainGo, `RequiresAuth: true`) {
		t.Fatalf("expected RequiresAuth: true on MCPToolSpec:\n%s", mainGo)
	}
	if !strings.Contains(mainGo, `runtime.WebhookHandler(shop.ProviderHook, runtime.WithPathParams("provider"), runtime.Idempotent())`) {
		t.Fatalf("expected WebhookHandler mount in main.go:\n%s", mainGo)
	}
}
