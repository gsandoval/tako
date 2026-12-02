package provision

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func repoRootForParity(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// TestGoAndCfireAnalyzerAndPlanParity builds functionally identical Go and
// cfire applications (entity accessed via a helper function, bucket write,
// secret read, queue publish, cron, custom domain) and asserts analyzer edges,
// derived IAM grants, and domain mappings match identically.
func TestGoAndCfireAnalyzerAndPlanParity(t *testing.T) {
	root := repoRootForParity(t)

	// 1. Equivalent Go app in isolated TempDir.
	goDir := filepath.Join(t.TempDir(), "parity")
	if err := os.MkdirAll(goDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		raw, err := os.ReadFile(filepath.Join(root, "examples", "hello", name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "go.mod" {
			s := strings.ReplaceAll(string(raw), "module github.com/gsandoval/tako-example-hello", "module example.com/parity")
			s = strings.ReplaceAll(s, "replace github.com/gsandoval/tako => ../..", "replace github.com/gsandoval/tako => "+root)
			raw = []byte(s)
		}
		if err := os.WriteFile(filepath.Join(goDir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	goSrc := `package parity

import (
	"strings"

	"github.com/gsandoval/tako"
)

type Item struct {
	ID  string ` + "`entity:\"id\" json:\"id\"`" + `
	Tag string ` + "`entity:\"index\" json:\"tag\"`" + `
}

type CreateReq struct {
	ID  string ` + "`json:\"id\"`" + `
	Tag string ` + "`json:\"tag\"`" + `
}

type Job struct {
	ID string ` + "`json:\"id\"`" + `
}

var (
	Parity  = tako.Service(tako.ServiceConfig{Domain: "app.example.com"})
	Items   = tako.Entity[Item]("items")
	Uploads = tako.Bucket("uploads")
	APIKey  = tako.Secret("api-key")
	Jobs    = tako.Queue[Job]("jobs")

	CreateItem = tako.API("POST /items", createItem)
	Nightly    = tako.Cron("every 24h", nightly)
)

func saveItem(ctx tako.Ctx, it Item) error {
	return Items.Put(ctx, it)
}

func createItem(ctx tako.Ctx, req CreateReq) (Item, error) {
	_ = APIKey.Value()
	it := Item{ID: req.ID, Tag: req.Tag}
	if err := saveItem(ctx, it); err != nil {
		return Item{}, err
	}
	if err := Uploads.Put(ctx, req.ID+".txt", tako.Blob{Reader: strings.NewReader(req.Tag), ContentType: "text/plain"}); err != nil {
		return Item{}, err
	}
	if err := Jobs.Publish(ctx, Job{ID: req.ID}); err != nil {
		return Item{}, err
	}
	return it, nil
}

func nightly(ctx tako.Ctx) error {
	return nil
}
`
	if err := os.WriteFile(filepath.Join(goDir, "app.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Equivalent cfire app in isolated TempDir.
	cfDir := filepath.Join(t.TempDir(), "parity")
	if err := os.MkdirAll(cfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfSrc := `package parity

import "core:tako"

type Item struct {
	id  str ` + "`entity:\"id\" json:\"id\"`" + `
	tag str ` + "`entity:\"index\" json:\"tag\"`" + `
}

type CreateReq struct {
	id  str ` + "`json:\"id\"`" + `
	tag str ` + "`json:\"tag\"`" + `
}

type Job struct {
	id str ` + "`json:\"id\"`" + `
}

ParitySvc := tako.service("parity", tako.ServiceOpts{domains: ["app.example.com"]})
Items     := tako.entity[Item]("items")
Uploads   := tako.bucket("uploads")
APIKey    := tako.secret("api-key")
Jobs      := tako.queue[Job]("jobs")

CreateItem := tako.api("POST /items", create_item)
Nightly    := tako.cron("every 24h", nightly)

fn save_item(ctx: tako.Ctx, it: Item) -> void! {
	Items.put(ctx, it)
}

fn create_item(ctx: tako.Ctx, req: CreateReq) -> Item! {
	_ = APIKey.get()
	it := Item{id: req.id, tag: req.tag}
	try save_item(ctx, it)
	Uploads.put(ctx, req.id + ".txt", req.tag)
	Jobs.publish(ctx, Job{id: req.id})
	return it
}

fn nightly(ctx: tako.Ctx) -> void! {
}
`
	if err := os.WriteFile(filepath.Join(cfDir, "app.cf"), []byte(cfSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	goTG, err := analyzer.Analyze(analyzer.Config{Dir: goDir})
	if err != nil {
		t.Fatalf("Analyze Go parity app: %v", err)
	}
	cfTG, err := analyzer.Analyze(analyzer.Config{Dir: cfDir})
	if err != nil {
		t.Fatalf("Analyze cfire parity app: %v", err)
	}

	summarizeGraph := func(label string, g *analyzer.AppGraph) (routes []string, domains []string, edges []string) {
		for _, svc := range g.Services {
			domains = append(domains, svc.AllDomains()...)
		}
		sort.Strings(domains)
		for _, h := range g.Handlers {
			if h.Route != "" {
				routes = append(routes, h.Route)
			}
		}
		sort.Strings(routes)
		for _, e := range g.Edges {
			if e.Kind == "resource" {
				edges = append(edges, e.ToKind+":"+e.To+":"+e.Verb)
			}
		}
		sort.Strings(edges)
		if !containsString(edges, "entity:items:write") {
			t.Fatalf("%s missing transitive helper edge entity:items:write; edges=%v", label, edges)
		}
		return routes, domains, edges
	}

	goRoutes, goDomains, goEdges := summarizeGraph("go", goTG)
	cfRoutes, cfDomains, cfEdges := summarizeGraph("cfire", cfTG)
	if !reflect.DeepEqual(goRoutes, cfRoutes) {
		t.Errorf("routes differ: go=%v cfire=%v", goRoutes, cfRoutes)
	}
	if !reflect.DeepEqual(goDomains, cfDomains) {
		t.Errorf("domains differ: go=%v cfire=%v", goDomains, cfDomains)
	}
	if !reflect.DeepEqual(goEdges, cfEdges) {
		t.Errorf("resource edges differ: go=%v cfire=%v", goEdges, cfEdges)
	}

	// 3. Compare provision.Desired IAM grants and domain mappings.
	summarizeDesired := func(label string, g *analyzer.AppGraph) (grants map[string][]string, domains []string) {
		images := map[string]string{}
		for _, s := range g.Services {
			images[s.Name] = "img@sha256:" + s.Name
		}
		cfg := Config{Project: "my-proj", ProjectNumber: "123456", Region: "us-central1", App: "parity", Env: DefaultEnv}
		desired, err := Desired(g, cfg, images)
		if err != nil {
			t.Fatalf("Desired(%s): %v", label, err)
		}
		primarySA := cfg.SAEmail(g.Services[0].Name)
		grants = map[string][]string{}
		for _, o := range desired {
			switch o.Kind {
			case KindIamGrants:
				raw, _ := o.Spec["bindings"].([]any)
				for _, b := range raw {
					m := b.(map[string]any)
					binding := m["role"].(string) + " → " + strings.ReplaceAll(m["member"].(string), primarySA, "<PRIMARY_SA>")
					grants[o.Name] = append(grants[o.Name], binding)
				}
				sort.Strings(grants[o.Name])
			case KindDomainMapping:
				domains = append(domains, o.Name)
			}
		}
		sort.Strings(domains)
		return grants, domains
	}

	goGrants, goMappedDomains := summarizeDesired("go", goTG)
	cfGrants, cfMappedDomains := summarizeDesired("cfire", cfTG)
	if !reflect.DeepEqual(goMappedDomains, cfMappedDomains) {
		t.Errorf("domain mappings differ: go=%v cfire=%v", goMappedDomains, cfMappedDomains)
	}
	if !reflect.DeepEqual(goGrants, cfGrants) {
		t.Errorf("derived IAM grants differ:\n  go:    %v\n  cfire: %v", goGrants, cfGrants)
	}
	if projGrants := cfGrants["project"]; !containsString(projGrants, "roles/datastore.user → serviceAccount:<PRIMARY_SA>") {
		t.Errorf("cfire missing derived roles/datastore.user grant; project grants=%v", projGrants)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
