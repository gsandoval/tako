package analyzer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
)

// IsCfireProject reports whether dir is a cfire project (has .cf files outside .tako and no go.mod).
func IsCfireProject(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		return false
	}
	var hasCf bool
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			base := filepath.Base(path)
			if base == ".tako" || base == ".cfire" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".cf") && !strings.HasSuffix(path, "_test.cf") {
			hasCf = true
		}
		return nil
	})
	return hasCf
}

func FindCfireBin() string {
	if env := os.Getenv("CFIRE_BIN"); env != "" {
		return env
	}
	if path, err := exec.LookPath("cfire"); err == nil {
		return path
	}
	local := "/Users/memo/Programming/cfire/cfire"
	if _, err := os.Stat(local); err == nil {
		return local
	}
	return "cfire"
}

func findCfireBin() string {
	return FindCfireBin()
}

// Cfire outline JSON structures emitted by `cfire outline --json <dir>`
type cfireOutlineOutput struct {
	Files map[string]cfireOutlineFile `json:"files"`
}

type cfireOutlineFile struct {
	Package    string               `json:"package"`
	Imports    []string             `json:"imports"`
	Types      []cfireOutlineType   `json:"types"`
	GlobalVars []cfireOutlineGlobal `json:"global_vars"`
	Functions  []cfireOutlineFunc   `json:"functions"`
}

type cfireOutlineType struct {
	Name   string              `json:"name"`
	Kind   string              `json:"kind"`
	Fields []cfireOutlineField `json:"fields"`
}

type cfireOutlineField struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Tag  string `json:"tag"`
}

type cfireOutlineGlobal struct {
	Name    string   `json:"name"`
	Line    int      `json:"line"`
	Call    string   `json:"call"`
	TypeArg string   `json:"type_arg"`
	Args    []string `json:"args"`
}

type cfireOutlineParam struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Intent    string `json:"intent"`
	Signature string `json:"signature"`
}

func (p *cfireOutlineParam) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		p.Signature = s
		parts := strings.SplitN(s, ":", 2)
		if len(parts) == 2 {
			p.Name = strings.TrimSpace(parts[0])
			p.Type = strings.TrimSpace(parts[1])
		}
		return nil
	}
	type alias cfireOutlineParam
	var obj alias
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	*p = cfireOutlineParam(obj)
	return nil
}

type cfireOutlineFunc struct {
	Name    string              `json:"name"`
	Params  []cfireOutlineParam `json:"params"`
	Returns string              `json:"returns"`
	Async   bool                `json:"async"`
}

var pathParamRegex = regexp.MustCompile(`\{([a-zA-Z0-9_]+)(?:\.\.\.)?\}`)

// analyzeCfire runs cfire outline --json and builds an AppGraph or ErrorList.
func analyzeCfire(cfg Config) (*TypedGraph, error) {
	cfireBin := findCfireBin()
	cmd := exec.Command(cfireBin, "outline", "--json", cfg.Dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("cfire outline --json failed: %w: %s", err, stderr.String())
	}

	var outline cfireOutlineOutput
	if err := json.Unmarshal(stdout.Bytes(), &outline); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cfire outline JSON: %w\noutput was: %s", err, stdout.String())
	}

	var errs ErrorList
	graph := &AppGraph{
		Module:    filepath.Base(cfg.Dir),
		Services:  []Service{},
		Resources: []Resource{},
		Handlers:  []Handler{},
		Edges:     []Edge{},
	}

	// Index all types and functions across all files
	typesByName := make(map[string]cfireOutlineType)
	funcsByName := make(map[string]cfireOutlineFunc)
	cfireTypes := make(map[string]CfireStruct)

	// Sort file paths for deterministic processing
	var filePaths []string
	for p := range outline.Files {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	takoMarker := string(filepath.Separator) + ".tako" + string(filepath.Separator)
	for _, p := range filePaths {
		f := outline.Files[p]
		isGenerated := strings.Contains(p, takoMarker) || strings.Contains(p, "/.tako/")
		pkgName := f.Package
		if pkgName == "" {
			pkgName = "main"
		}
		for _, t := range f.Types {
			typesByName[t.Name] = t
			if !isGenerated && (t.Kind == "struct" || len(t.Fields) > 0) {
				cs := CfireStruct{
					Package: pkgName,
					Name:    t.Name,
					Fields:  make([]CfireField, 0, len(t.Fields)),
				}
				for _, fld := range t.Fields {
					cs.Fields = append(cs.Fields, CfireField{
						Name: fld.Name,
						Type: fld.Type,
						Tag:  fld.Tag,
					})
				}
				cfireTypes[pkgName+"."+t.Name] = cs
				if pkgName == graph.Module {
					cfireTypes[t.Name] = cs
				} else if _, exists := cfireTypes[t.Name]; !exists {
					cfireTypes[t.Name] = cs
				}
			}
		}
		for _, fn := range f.Functions {
			funcsByName[fn.Name] = fn
		}
	}

	// Collect service handlers
	serviceHandlerMap := make(map[string][]string) // service name -> handler var names
	var workerHandlers []Handler
	var pendingAlerts []pendingCfireAlert

	for _, p := range filePaths {
		f := outline.Files[p]
		pkgName := f.Package
		if pkgName == "" {
			pkgName = "main"
		}
		defaultSvc := pkgName

		for _, gv := range f.GlobalVars {
			pos := fmt.Sprintf("%s:%d:1", p, gv.Line)
			if !strings.HasPrefix(gv.Call, "tako.") {
				continue
			}
			ctor := strings.TrimPrefix(gv.Call, "tako.")

			switch ctor {
			case "entity":
				resName := ""
				if len(gv.Args) > 0 {
					resName = gv.Args[0]
				}
				if resName == "" {
					errs = append(errs, &Error{
						Pos:  pos,
						Msg:  "entity name must be a non-empty string literal",
						Rule: "const-name",
					})
				}

				entityType, exists := typesByName[gv.TypeArg]
				var indexes []string
				var ttlField string
				if exists {
					var idFields []cfireOutlineField
					for _, fld := range entityType.Fields {
						tag := reflect.StructTag(fld.Tag)
						etag := tag.Get("entity")
						wireName := cfireJSONFieldName(fld)
						if etag == "id" {
							idFields = append(idFields, fld)
						} else if etag == "index" {
							indexes = append(indexes, wireName)
						} else if etag == "ttl" {
							ttlField = wireName
						}
					}

					if len(idFields) == 0 {
						errs = append(errs, &Error{
							Pos:  pos,
							Msg:  fmt.Sprintf("entity %q type %s must have exactly one field tagged `entity:\"id\"`", resName, gv.TypeArg),
							Rule: "entity-id",
						})
					} else if len(idFields) > 1 {
						errs = append(errs, &Error{
							Pos:  pos,
							Msg:  fmt.Sprintf("entity %q type %s has multiple fields tagged `entity:\"id\"`", resName, gv.TypeArg),
							Rule: "entity-id",
						})
					} else if idFields[0].Type != "str" && idFields[0].Type != "string" {
						errs = append(errs, &Error{
							Pos:  pos,
							Msg:  fmt.Sprintf("entity %q id field %s must have type str (got %s)", resName, idFields[0].Name, idFields[0].Type),
							Rule: "entity-id",
						})
					}
				}

				graph.Resources = append(graph.Resources, Resource{
					Kind:     "entity",
					Name:     resName,
					Var:      gv.Name,
					Package:  pkgName,
					Type:     gv.TypeArg,
					Indexes:  indexes,
					TTLField: ttlField,
					Pos:      pos,
				})

			case "bucket", "queue", "topic", "cache", "lock", "secret", "counter", "histogram", "site", "job", "disk", "flag", "audit", "push", "docs":
				resName := ""
				if len(gv.Args) > 0 {
					resName = gv.Args[0]
				}
				if resName == "" {
					errs = append(errs, &Error{
						Pos:  pos,
						Msg:  fmt.Sprintf("%s name must be a non-empty string literal", ctor),
						Rule: "const-name",
					})
				} else if !validResourceName(ctor, resName) {
					errs = append(errs, &Error{
						Pos: pos,
						Msg: fmt.Sprintf("tako.%s name %q is not usable as a physical name — use lowercase letters, "+
							"digits and hyphens (a-z, 0-9, -), starting and ending with a letter or digit",
							ctor, resName),
						Rule: "resource-name",
					})
				}
				res := Resource{
					Kind:    ctor,
					Name:    resName,
					Var:     gv.Name,
					Package: pkgName,
					Type:    gv.TypeArg,
					Pos:     pos,
				}
				if ctor == "site" {
					res.Dir = resName
				}
				if ctor == "disk" {
					rawOpts := strings.Join(gv.Args[1:], " ") + " " + cfireDeclSource(p, gv.Line)
					res.Config = parseCfireDiskOpts(rawOpts, resName, pos, &errs)
				}
				if ctor == "docs" {
					rawOpts := strings.Join(gv.Args[1:], " ") + " " + cfireDeclSource(p, gv.Line)
					res.Config, res.DocsSlices = parseCfireDocsOpts(rawOpts)
				}
				graph.Resources = append(graph.Resources, res)

			case "auth":
				var providers []string
				for _, arg := range gv.Args {
					a := strings.TrimSpace(arg)
					if a == "google" || a == "email" {
						providers = append(providers, a)
					}
				}
				if len(providers) == 0 {
					providers = []string{"google"}
				}
				rawOpts := strings.Join(gv.Args, " ") + " " + cfireDeclSource(p, gv.Line)
				oauthEnabled := cfireOAuthRe.MatchString(rawOpts)
				graph.Resources = append(graph.Resources, Resource{
					Kind:      "auth",
					Name:      "auth",
					Var:       gv.Name,
					Package:   pkgName,
					Providers: providers,
					OAuth:     oauthEnabled,
					Pos:       pos,
				})

			case "service":
				rawOpts := strings.Join(gv.Args, " ") + " " + cfireDeclSource(p, gv.Line)
				dom, doms := parseCfireServiceDomains(rawOpts, pos, &errs)
				graph.Resources = append(graph.Resources, Resource{
					Kind:    "service",
					Name:    gv.Name,
					Var:     pkgName + "." + gv.Name,
					Package: pkgName,
					Domain:  dom,
					Domains: doms,
					Pos:     pos,
				})

			case "alert_email", "alert_webhook", "alert_topic":
				target := ""
				if len(gv.Args) > 0 {
					target = gv.Args[0]
				}
				ck := map[string]string{
					"alert_email":   "email",
					"alert_webhook": "webhook_tokenauth",
					"alert_topic":   "pubsub",
				}[ctor]
				graph.Resources = append(graph.Resources, Resource{
					Kind:        "channel",
					Name:        gv.Name,
					ChannelKind: ck,
					Target:      target,
					Var:         pkgName + "." + gv.Name,
					Package:     pkgName,
					Pos:         pos,
				})

			case "alert":
				resIdx := len(graph.Resources)
				graph.Resources = append(graph.Resources, Resource{
					Kind:    "alert",
					Name:    gv.Name,
					Var:     pkgName + "." + gv.Name,
					Package: pkgName,
					Pos:     pos,
				})
				var expr string
				var chArgs []string
				if len(gv.Args) > 0 {
					expr = gv.Args[0]
				}
				if len(gv.Args) > 1 {
					chArgs = append(chArgs, gv.Args[1:]...)
				}
				pendingAlerts = append(pendingAlerts, pendingCfireAlert{
					resIdx:      resIdx,
					pkgName:     pkgName,
					pos:         pos,
					expr:        expr,
					channelArgs: chArgs,
				})

			case "webhook":
				route := ""
				if len(gv.Args) > 0 {
					route = gv.Args[0]
				}
				if route == "" {
					errs = append(errs, &Error{
						Pos:  pos,
						Msg:  "tako.webhook route must be a non-empty string literal",
						Rule: "const-route",
					})
				} else {
					routePath := route
					if i := strings.IndexByte(routePath, ' '); i >= 0 {
						routePath = routePath[i+1:]
					}
					if strings.HasPrefix(routePath, "/_tako/") || routePath == "/_tako" {
						errs = append(errs, &Error{
							Pos:  pos,
							Msg:  fmt.Sprintf("route %q is inside /_tako/, which tako reserves — choose a path outside it", route),
							Rule: "reserved-prefix",
						})
					}
				}
				rawOpts := strings.Join(gv.Args[1:], " ") + " " + cfireDeclSource(p, gv.Line)
				ro := parseCfireRouteOpts(rawOpts)
				if ro.requiresAuth || ro.policy != "" || ro.private || ro.maxAge > 0 || ro.tool != "" {
					errs = append(errs, &Error{
						Pos:  pos,
						Msg:  fmt.Sprintf("tako.Webhook route %q cannot set SignIn, Allow, Private, MaxAge, or Tool — webhooks authenticate via provider signatures, not sessions", route),
						Rule: "webhook-route",
					})
				}
				hookFn := ""
				if len(gv.Args) > 1 {
					hookFn = strings.TrimSpace(gv.Args[1])
				}
				h := Handler{
					Kind:       "webhook",
					Var:        gv.Name,
					FuncName:   hookFn,
					Package:    pkgName,
					Service:    defaultSvc,
					Route:      route,
					ReqType:    "tako.WebhookReq",
					Idempotent: ro.idempotent,
					Pos:        pos,
				}
				graph.Handlers = append(graph.Handlers, h)
				serviceHandlerMap[defaultSvc] = append(serviceHandlerMap[defaultSvc], gv.Name)

			case "role":
				if len(gv.Args) > 0 && gv.Args[0] != "" {
					graph.Roles = appendUnique(graph.Roles, gv.Args[0])
				}

			case "api", "page":
				route := ""
				handlerName := ""
				if len(gv.Args) > 0 {
					route = gv.Args[0]
				}
				if len(gv.Args) > 1 {
					handlerName = gv.Args[1]
				}

				if route == "" {
					errs = append(errs, &Error{
						Pos:  pos,
						Msg:  fmt.Sprintf("tako.%s route must be a non-empty string literal", ctor),
						Rule: "const-name",
					})
				}

				var reqType, resType string
				var bindings []Binding
				fn, fnFound := funcsByName[handlerName]
				if fnFound {
					resType = strings.TrimSuffix(fn.Returns, "!")
					for _, param := range fn.Params {
						pName := strings.TrimSpace(param.Name)
						pType := strings.TrimSpace(param.Type)
						if pName == "req" || (!strings.Contains(pType, "Ctx") && !strings.Contains(pType, "ctx")) {
							reqType = pType
						}
					}
				}

				// Inspect path and query bindings from ReqType
				var hasBody bool
				if reqType != "" {
					if st, ok := typesByName[reqType]; ok {
						routeParamMatches := pathParamRegex.FindAllStringSubmatch(route, -1)
						routeParams := make(map[string]bool)
						for _, m := range routeParamMatches {
							if len(m) > 1 {
								routeParams[m[1]] = true
							}
						}

						pathFields := make(map[string]bool)
						for _, fld := range st.Fields {
							tag := reflect.StructTag(fld.Tag)
							if p := tag.Get("path"); p != "" {
								pathFields[p] = true
								bindings = append(bindings, Binding{
									Field: fld.Name,
									Kind:  "path",
									Name:  p,
									Type:  fld.Type,
								})
								if !routeParams[p] {
									errs = append(errs, &Error{
										Pos:  pos,
										Msg:  fmt.Sprintf("request struct %s specifies path %q not found in route %q", reqType, p, route),
										Rule: "route-params",
									})
								}
							} else if q := tag.Get("query"); q != "" {
								bindings = append(bindings, Binding{
									Field: fld.Name,
									Kind:  "query",
									Name:  q,
									Type:  fld.Type,
								})
							} else if fm := tag.Get("form"); fm != "" {
								bindings = append(bindings, Binding{
									Field: fld.Name,
									Kind:  "form",
									Name:  fm,
									Type:  fld.Type,
								})
								if tag.Get("json") != "" {
									hasBody = true
								}
							} else if h := tag.Get("header"); h != "" {
								bindings = append(bindings, Binding{
									Field: fld.Name,
									Kind:  "header",
									Name:  h,
									Type:  fld.Type,
								})
							} else {
								hasBody = true
							}
						}

						for rp := range routeParams {
							if !pathFields[rp] {
								errs = append(errs, &Error{
									Pos:  pos,
									Msg:  fmt.Sprintf("route parameter %q has no matching field in request struct %s", rp, reqType),
									Rule: "route-params",
								})
							}
						}
					}
				}

				rawOpts := strings.Join(gv.Args[2:], " ") + " " + cfireDeclSource(p, gv.Line)
				ro := parseCfireRouteOpts(rawOpts)
				resBlob := resType == "Blob" || resType == "tako.Blob" || resType == "tako::Blob"
				toolSchema := ""
				if ro.tool != "" {
					toolSchema = `{"type":"object"}`
				}
				h := Handler{
					Kind:         ctor,
					Var:          gv.Name,
					FuncName:     handlerName,
					Package:      pkgName,
					Service:      defaultSvc,
					Route:        route,
					ReqType:      reqType,
					ReqRef:       reqType,
					ResRef:       resType,
					Bindings:     bindings,
					HasBody:      hasBody,
					ResBlob:      resBlob,
					RequiresAuth: ro.requiresAuth || ro.policy != "",
					Policy:       ro.policy,
					Private:      ro.private,
					MaxAge:       ro.maxAge,
					Idempotent:   ro.idempotent,
					Tool:         ro.tool,
					ToolSchema:   toolSchema,
					Pos:          pos,
				}
				graph.Handlers = append(graph.Handlers, h)
				serviceHandlerMap[defaultSvc] = append(serviceHandlerMap[defaultSvc], gv.Name)

			case "worker":
				queueBinding := ""
				if len(gv.Args) > 0 {
					queueBinding = gv.Args[0]
				}
				var reqType string
				for _, r := range graph.Resources {
					if r.Var == queueBinding || r.Name == queueBinding {
						if r.Name != "" {
							queueBinding = r.Name
						}
						if r.Type != "" {
							reqType = r.Type
						}
						break
					}
				}
				if len(gv.Args) > 1 {
					if fn, ok := funcsByName[gv.Args[1]]; ok {
						for _, param := range fn.Params {
							pName := strings.TrimSpace(param.Name)
							pType := strings.TrimSpace(param.Type)
							if pName != "ctx" && !strings.Contains(pType, "Ctx") {
								reqType = pType
							}
						}
					}
				}
				svcName := strings.ToLower(gv.Name)
				workerFn := ""
				if len(gv.Args) > 1 {
					workerFn = strings.TrimSpace(gv.Args[1])
				}
				h := Handler{
					Kind:     "worker",
					Var:      gv.Name,
					FuncName: workerFn,
					Package:  pkgName,
					Service: svcName,
					Binding: queueBinding,
					ReqType: reqType,
					ReqRef:  reqType,
					Pos:     pos,
				}
				workerHandlers = append(workerHandlers, h)
				graph.Handlers = append(graph.Handlers, h)

			case "subscribe":
				topicBinding := ""
				if len(gv.Args) > 0 {
					topicBinding = gv.Args[0]
				}
				var reqType string
				for _, r := range graph.Resources {
					if r.Var == topicBinding || r.Name == topicBinding {
						if r.Name != "" {
							topicBinding = r.Name
						}
						if r.Type != "" {
							reqType = r.Type
						}
						break
					}
				}
				if len(gv.Args) > 1 {
					if fn, ok := funcsByName[gv.Args[1]]; ok {
						for _, param := range fn.Params {
							pName := strings.TrimSpace(param.Name)
							pType := strings.TrimSpace(param.Type)
							if pName != "ctx" && !strings.Contains(pType, "Ctx") {
								reqType = pType
							}
						}
					}
				}
				svcName := strings.ToLower(gv.Name)
				subFn := ""
				if len(gv.Args) > 1 {
					subFn = strings.TrimSpace(gv.Args[1])
				}
				h := Handler{
					Kind:        "subscribe",
					Var:         gv.Name,
					FuncName:    subFn,
					Package:     pkgName,
					Service:     svcName,
					Binding:     topicBinding,
					BindingKind: "topic",
					ReqType:     reqType,
					ReqRef:      reqType,
					Pos:         pos,
				}
				graph.Handlers = append(graph.Handlers, h)
				serviceHandlerMap[svcName] = append(serviceHandlerMap[svcName], gv.Name)

			case "cron":
				schedule := ""
				if len(gv.Args) > 0 {
					schedule = gv.Args[0]
				}
				cronFn := ""
				if len(gv.Args) > 1 {
					cronFn = strings.TrimSpace(gv.Args[1])
				}
				h := Handler{
					Kind:     "cron",
					Var:      gv.Name,
					FuncName: cronFn,
					Package:  pkgName,
					Service:  defaultSvc,
					Schedule: schedule,
					Pos:      pos,
				}
				graph.Handlers = append(graph.Handlers, h)
				serviceHandlerMap[defaultSvc] = append(serviceHandlerMap[defaultSvc], gv.Name)

			case "runner":
				jobBinding := ""
				if len(gv.Args) > 0 {
					jobBinding = gv.Args[0]
				}
				var reqType string
				for _, r := range graph.Resources {
					if r.Var == jobBinding || r.Name == jobBinding {
						if r.Name != "" {
							jobBinding = r.Name
						}
						if r.Type != "" {
							reqType = r.Type
						}
						break
					}
				}
				if len(gv.Args) > 1 {
					if fn, ok := funcsByName[gv.Args[1]]; ok {
						for _, param := range fn.Params {
							pName := strings.TrimSpace(param.Name)
							pType := strings.TrimSpace(param.Type)
							if pName != "ctx" && !strings.Contains(pType, "Ctx") {
								reqType = pType
							}
						}
					}
				}
				svcName := strings.ToLower(gv.Name)
				runnerFn := ""
				if len(gv.Args) > 1 {
					runnerFn = strings.TrimSpace(gv.Args[1])
				}
				h := Handler{
					Kind:     "job",
					Var:      gv.Name,
					FuncName: runnerFn,
					Package:  pkgName,
					Service: svcName,
					Binding: jobBinding,
					ReqType: reqType,
					ReqRef:  reqType,
					Pos:     pos,
				}
				workerHandlers = append(workerHandlers, h)
				graph.Handlers = append(graph.Handlers, h)

			case "singleton":
				svcName := strings.ToLower(gv.Name)
				singletonFn := ""
				if len(gv.Args) > 0 {
					singletonFn = strings.TrimSpace(gv.Args[0])
				}
				h := Handler{
					Kind:     "singleton",
					Var:      gv.Name,
					FuncName: singletonFn,
					Package:  pkgName,
					Service: svcName,
					Pos:     pos,
				}
				workerHandlers = append(workerHandlers, h)
				graph.Handlers = append(graph.Handlers, h)
			}
		}
	}

	resolveCfireAlerts(graph, pendingAlerts, &errs)

	checkReadOnlyDisks(graph, nil, &errs)
	if len(errs) > 0 {
		return nil, errs
	}

	// Build default services
	var svcNames []string
	for name := range serviceHandlerMap {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		graph.Services = append(graph.Services, Service{
			Name:     name,
			Package:  name,
			Handlers: serviceHandlerMap[name],
			Profile:  "default",
		})
	}

	// Build worker, job, and singleton services
	for _, wh := range workerHandlers {
		profile := "batch"
		if wh.Kind == "singleton" {
			profile = "singleton"
		}
		graph.Services = append(graph.Services, Service{
			Name:      wh.Service,
			Package:   wh.Package,
			Handlers:  []string{wh.Var},
			Profile:   profile,
			Job:       wh.Kind == "job",
			Singleton: wh.Kind == "singleton",
		})
	}

	// Derive Datastore composite indexes from .cf query chains before emitting resource edges.
	extractCfireQueryComposites(filePaths, cfg.Dir, graph)

	// Emit per-handler resource edges by walking each handler's transitive
	// same-package call graph over stripped .cf function bodies.
	extractCfireResourceEdges(filePaths, outline, graph)

	applyDomains(graph, &errs)
	checkRouteConflicts(graph, &errs)
	checkMixedIngress(graph.Handlers, &errs)
	if len(errs) > 0 {
		return nil, errs
	}

	return &TypedGraph{
		Graph:      graph,
		Dir:        cfg.Dir,
		CfireTypes: cfireTypes,
	}, nil
}

var (
	cfireEphemeralRe = regexp.MustCompile(`(?:\.?ephemeral)\s*[:=]\s*true\b`)
	cfireReadOnlyRe  = regexp.MustCompile(`(?:\.?read_?only)\s*[:=]\s*true\b`)
	cfireSizeLimitRe = regexp.MustCompile(`(?:\.?size_limit)\s*[:=]\s*"([^"]*)"`)
)

func cfireDeclSource(filePath string, startLine int) string {
	if startLine <= 0 {
		return ""
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if startLine > len(lines) {
		return ""
	}
	var b strings.Builder
	depth := 0
	started := false
	for i := startLine - 1; i < len(lines); i++ {
		line := lines[i]
		b.WriteString(line)
		b.WriteByte('\n')
		for _, ch := range line {
			if ch == '(' {
				depth++
				started = true
			} else if ch == ')' {
				depth--
			}
		}
		if started && depth <= 0 {
			break
		}
	}
	return b.String()
}

func parseCfireDiskOpts(raw, resName, pos string, errs *ErrorList) map[string]string {
	ephemeral := cfireEphemeralRe.MatchString(raw)
	readOnly := cfireReadOnlyRe.MatchString(raw)
	sizeLimit := ""
	if m := cfireSizeLimitRe.FindStringSubmatch(raw); len(m) > 1 {
		sizeLimit = m[1]
	}
	if sizeLimit != "" {
		if !ephemeral {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("disk %q sets SizeLimit without Ephemeral: true — SizeLimit only caps in-memory ephemeral disks; persistent disks are backed by Cloud Storage", resName),
				Rule: "footprint",
			})
		} else if mi, ok := memMi(sizeLimit); !ok || mi < 1 || mi > 32*1024 {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("disk %q SizeLimit must be a memory size like \"512Mi\" or \"2Gi\" (up to 32Gi); got %q", resName, sizeLimit),
				Rule: "footprint",
			})
		}
	}
	if !readOnly && !ephemeral && sizeLimit == "" {
		return nil
	}
	cfg := map[string]string{}
	if readOnly {
		cfg["readonly"] = "true"
	}
	if ephemeral {
		cfg["ephemeral"] = "true"
	}
	if sizeLimit != "" {
		cfg["size_limit"] = sizeLimit
	}
	return cfg
}

var (
	cfirePublicRe = regexp.MustCompile(`(?:\.?public)\s*[:=]\s*true\b`)
	cfireLevelRe  = regexp.MustCompile(`(?:\.?level)\s*[:=]\s*"?([a-z_]+)"?`)
)

func parseCfireDocsOpts(raw string) (map[string]string, []string) {
	public := cfirePublicRe.MatchString(raw)
	hasLevel := false
	level := ""
	if m := cfireLevelRe.FindStringSubmatch(raw); len(m) > 1 {
		hasLevel = true
		lv := strings.TrimPrefix(m[1], "docs_")
		if lv == "public" || lv == "internal" || lv == "full" {
			level = lv
		}
	}
	cherry := map[string]bool{}
	for _, s := range AllDocsSlices {
		re := regexp.MustCompile(fmt.Sprintf(`(?i)(?:\.?%s)\s*[:=]\s*true\b`, s))
		if re.MatchString(raw) {
			cherry[s] = true
		}
	}
	slices, effLevel := ResolveDocsSlices(level, hasLevel, cherry)
	cfg := map[string]string{"level": effLevel}
	if public {
		cfg["public"] = "true"
	}
	return cfg, slices
}

var (
	cfireOAuthRe      = regexp.MustCompile(`(?:\.?oauth)\s*[:=]\s*true\b`)
	cfireDomainRe     = regexp.MustCompile(`(?:\.?domain)\s*[:=]\s*"([^"]+)"`)
	cfireDomainsRe    = regexp.MustCompile(`(?:\.?domains)\s*[:=]\s*\[([^\]]*)\]`)
	cfireQuotedItemRe = regexp.MustCompile(`"([^"]+)"`)
	cfireSignInRe     = regexp.MustCompile(`(?:\.?sign_in)\s*[:=]\s*true\b`)
	cfirePrivateRe    = regexp.MustCompile(`(?:\.?private)\s*[:=]\s*true\b`)
	cfireIdempRe      = regexp.MustCompile(`(?:\.?idempotent)\s*[:=]\s*true\b`)
	cfireAllowRe      = regexp.MustCompile(`(?:\.?allow)\s*[:=]\s*"?([A-Za-z0-9_]+)"?`)
	cfireMaxAgeRe     = regexp.MustCompile(`(?:\.?max_age)\s*[:=]\s*(\d+)`)
	cfireToolRe       = regexp.MustCompile(`(?:\.?tool)\s*[:=]\s*"([^"]+)"`)
)

func parseCfireServiceDomains(raw, pos string, errs *ErrorList) (string, []string) {
	var all []string
	seen := map[string]bool{}
	add := func(d string) {
		if d == "" || seen[d] {
			return
		}
		if why := domainProblem(d); why != "" {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  "tako.ServiceConfig.Domain " + why,
				Rule: "domain",
			})
			return
		}
		seen[d] = true
		all = append(all, d)
	}
	if m := cfireDomainRe.FindStringSubmatch(raw); len(m) > 1 {
		add(m[1])
	}
	if m := cfireDomainsRe.FindStringSubmatch(raw); len(m) > 1 {
		for _, item := range cfireQuotedItemRe.FindAllStringSubmatch(m[1], -1) {
			if len(item) > 1 {
				add(item[1])
			}
		}
	}
	if len(all) == 0 {
		return "", nil
	}
	if len(all) == 1 {
		return all[0], nil
	}
	return all[0], all
}

type cfireRouteOpts struct {
	requiresAuth bool
	policy       string
	private      bool
	maxAge       int
	idempotent   bool
	tool         string
}

func parseCfireRouteOpts(raw string) cfireRouteOpts {
	var out cfireRouteOpts
	out.requiresAuth = cfireSignInRe.MatchString(raw)
	out.private = cfirePrivateRe.MatchString(raw)
	out.idempotent = cfireIdempRe.MatchString(raw)
	if m := cfireAllowRe.FindStringSubmatch(raw); len(m) > 1 && m[1] != "nil" {
		out.policy = m[1]
	}
	if m := cfireMaxAgeRe.FindStringSubmatch(raw); len(m) > 1 {
		fmt.Sscanf(m[1], "%d", &out.maxAge)
	}
	if m := cfireToolRe.FindStringSubmatch(raw); len(m) > 1 {
		out.tool = m[1]
	}
	return out
}

var (
	cfireFnDeclRe     = regexp.MustCompile(`\b(?:pub\s+)?(?:async\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	cfireCallIdentRe  = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	cfireResMethodRe  = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\.([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
)

// stripCfireCommentsAndStrings replaces comments and string literals with spaces
// so brace-depth scanning and identifier matching ignore HTML/SQL/prose text.
func stripCfireCommentsAndStrings(src string) string {
	b := []byte(src)
	out := make([]byte, len(b))
	for i := 0; i < len(b); i++ {
		if i+1 < len(b) && b[i] == '/' && b[i+1] == '/' {
			out[i] = ' '
			out[i+1] = ' '
			i += 2
			for i < len(b) && b[i] != '\n' {
				out[i] = ' '
				i++
			}
			if i < len(b) {
				out[i] = '\n'
			}
			continue
		}
		if i+1 < len(b) && b[i] == '/' && b[i+1] == '*' {
			out[i] = ' '
			out[i+1] = ' '
			i += 2
			for i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/') {
				out[i] = ' '
				i++
			}
			if i+1 < len(b) {
				out[i] = ' '
				out[i+1] = ' '
				i++
			}
			continue
		}
		if b[i] == '"' || b[i] == '`' {
			q := b[i]
			out[i] = ' '
			i++
			for i < len(b) && b[i] != q {
				if q == '"' && b[i] == '\\' && i+1 < len(b) {
					out[i] = ' '
					out[i+1] = ' '
					i += 2
					continue
				}
				out[i] = ' '
				i++
			}
			if i < len(b) {
				out[i] = ' '
			}
			continue
		}
		out[i] = b[i]
	}
	return string(out)
}

func parseCfireFunctionBodies(src string) map[string]string {
	clean := stripCfireCommentsAndStrings(src)
	bodies := map[string]string{}
	locs := cfireFnDeclRe.FindAllStringSubmatchIndex(clean, -1)
	for _, loc := range locs {
		name := clean[loc[2]:loc[3]]
		// Match balanced parameter parens starting at the '(' in loc[0]:loc[1].
		parenDepth := 1
		pos := loc[1]
		for pos < len(clean) && parenDepth > 0 {
			switch clean[pos] {
			case '(':
				parenDepth++
			case ')':
				parenDepth--
			}
			pos++
		}
		// Advance to opening '{' of the function body.
		for pos < len(clean) && clean[pos] != '{' {
			if clean[pos] == ';' {
				break
			}
			pos++
		}
		if pos >= len(clean) || clean[pos] != '{' {
			continue
		}
		bodyStart := pos + 1
		braceDepth := 1
		pos++
		for pos < len(clean) && braceDepth > 0 {
			switch clean[pos] {
			case '{':
				braceDepth++
			case '}':
				braceDepth--
			}
			pos++
		}
		if braceDepth == 0 {
			bodies[name] = clean[bodyStart : pos-1]
		}
	}
	return bodies
}

func cfireResourceVerb(kind, method string) (string, bool) {
	switch kind {
	case "entity":
		switch method {
		case "get", "list", "query", "count", "scan", "lookup":
			return "read", true
		case "put", "create", "update", "delete", "tx", "set":
			return "write", true
		}
	case "bucket":
		switch method {
		case "get", "open", "stat", "list", "read":
			return "read", true
		case "put", "create", "delete", "take", "write":
			return "write", true
		case "signed_upload", "sign":
			return "sign", true
		}
	case "queue", "topic":
		switch method {
		case "enqueue", "publish", "send":
			return "publish", true
		}
	case "secret":
		switch method {
		case "get", "value", "str":
			return "read", true
		}
	case "auth":
		switch method {
		case "get", "list", "verify":
			return "read", true
		case "users", "create", "set_role", "delete", "update":
			return "write", true
		}
	}
	return "", false
}

func extractCfireResourceEdges(filePaths []string, outline cfireOutlineOutput, graph *AppGraph) {
	// Map package -> fnName -> cleaned body.
	pkgFnBodies := map[string]map[string]string{}
	for _, p := range filePaths {
		f := outline.Files[p]
		pkgName := f.Package
		if pkgName == "" {
			pkgName = "main"
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if pkgFnBodies[pkgName] == nil {
			pkgFnBodies[pkgName] = map[string]string{}
		}
		for fnName, body := range parseCfireFunctionBodies(string(raw)) {
			pkgFnBodies[pkgName][fnName] = body
		}
	}

	// Index declared resources by (package, shortVarName).
	type resKey struct{ pkg, shortVar string }
	resByVar := map[resKey]Resource{}
	for _, r := range graph.Resources {
		if r.Var == "" {
			continue
		}
		short := strings.TrimPrefix(r.Var, r.Package+".")
		resByVar[resKey{pkg: r.Package, shortVar: short}] = r
	}

	seen := map[Edge]bool{}
	var extracted []Edge
	for _, h := range graph.Handlers {
		if h.FuncName == "" {
			continue
		}
		bodies := pkgFnBodies[h.Package]
		if len(bodies) == 0 {
			continue
		}
		// Strip pkg. prefix if FuncName is package-qualified.
		entryFn := strings.TrimPrefix(h.FuncName, h.Package+".")
		if _, ok := bodies[entryFn]; !ok {
			continue
		}
		// Transitive closure of same-package helper functions reachable from entryFn.
		visited := map[string]bool{entryFn: true}
		queue := []string{entryFn}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			body := bodies[cur]
			for _, m := range cfireResMethodRe.FindAllStringSubmatch(body, -1) {
				if r, ok := resByVar[resKey{pkg: h.Package, shortVar: m[1]}]; ok {
					if verb, ok := cfireResourceVerb(r.Kind, m[2]); ok {
						e := Edge{
							From:   h.Var,
							To:     r.Name,
							ToKind: r.Kind,
							Kind:   "resource",
							Verb:   verb,
						}
						if !seen[e] {
							seen[e] = true
							extracted = append(extracted, e)
						}
					}
				}
			}
			for _, cm := range cfireCallIdentRe.FindAllStringSubmatch(body, -1) {
				callee := cm[1]
				if !visited[callee] {
					if _, isLocalFn := bodies[callee]; isLocalFn {
						visited[callee] = true
						queue = append(queue, callee)
					}
				}
			}
		}
	}

	sort.Slice(extracted, func(i, j int) bool {
		a, b := extracted[i], extracted[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.ToKind != b.ToKind {
			return a.ToKind < b.ToKind
		}
		if a.To != b.To {
			return a.To < b.To
		}
		return a.Verb < b.Verb
	})
	graph.Edges = append(graph.Edges, extracted...)
}
