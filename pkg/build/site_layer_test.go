package build

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
)

func TestAssembleBundlesCfireSiteDir(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "store-bin")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tplDir := filepath.Join(dir, "web", "templates")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "layout.html"), []byte("<html>{{block \"content\" .}}{{end}}</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	siteMetaDir := filepath.Join(dir, ".tako", "gen", "storefront")
	if err := os.MkdirAll(siteMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteMetaDir, "site_dir.txt"), []byte("./web"), 0o644); err != nil {
		t.Fatal(err)
	}

	absDir, relDir := resolveSiteDir(Options{Dir: dir}, "storefront")
	if relDir != "web" || absDir != filepath.Join(dir, "web") {
		t.Fatalf("resolveSiteDir = (%q, %q), want (%q, %q)", absDir, relDir, filepath.Join(dir, "web"), "web")
	}

	img, err := assemble(empty.Image, bin, "storefront", "mechadrop", absDir, relDir)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Config.WorkingDir != "/app" {
		t.Fatalf("WorkingDir = %q, want /app", cfg.Config.WorkingDir)
	}
	layers, err := img.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("unexpected layers: %v", err)
	}
	rc, err := layers[0].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	seen := map[string]bool{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[hdr.Name] = true
	}
	if !seen["app/storefront"] || !seen["app/web/templates/layout.html"] {
		t.Fatalf("tar missing expected entries: %+v", seen)
	}
}
