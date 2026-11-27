package analyzer

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"strings"
	"time"

	"github.com/gsandoval/tako/internal/routes"
	"golang.org/x/tools/go/packages"
)

// bindableTypes are the field types path:/query:/form: tags may bind in
// v0.
var bindableTypes = map[string]string{
	"string":   "string",
	"[]string": "[]string",
	"bool":     "bool",
	"int":      "int",
	"int64":    "int64",
	"float64":  "float64",
}

// bindableList names the types a tag of this kind accepts, for the
// error text. path: is the short list: a route segment is one value, so
// []string is a shape the router can never produce.
func bindableList(kind string) string {
	if kind == "path" {
		return "string, bool, int, int64, or float64"
	}
	return "string, []string, bool, int, int64, or float64"
}

// extractAPI validates one tako.API declaration and returns its AppGraph
// entry. It appends every rule violation it finds to errs and returns nil
// when any occurred.
func extractAPI(dir string, pkg *packages.Package, name *ast.Ident, call *ast.CallExpr, policyVars map[types.Object]string, roleNames map[string][]string, errs *ErrorList) *Handler {
	return extractRoute("API", dir, pkg, name, call, policyVars, roleNames, errs)
}

// extractPage validates one tako.Page declaration — the same route +
// tagged-Req shape as API, except pages receive browser forms, never
// JSON bodies, and render HTML (the signature enforces the result).
func extractPage(dir string, pkg *packages.Package, name *ast.Ident, call *ast.CallExpr, policyVars map[types.Object]string, roleNames map[string][]string, errs *ErrorList) *Handler {
	return extractRoute("Page", dir, pkg, name, call, policyVars, roleNames, errs)
}

// extractWebhook validates one tako.Webhook declaration. Webhooks receive
// raw request bytes and headers for provider signature verification and may not
// declare SignIn, Allow, Private, MaxAge, or Tool.
func extractWebhook(dir string, pkg *packages.Package, name *ast.Ident, call *ast.CallExpr, errs *ErrorList) *Handler {
	if !checkHandlerVar("Webhook", dir, pkg, name, errs) || len(call.Args) < 2 {
		return nil
	}
	bad := false
	fail := func(e *Error) { *errs = append(*errs, e); bad = true }

	route, err := constString(pkg, call.Args[0])
	if err != nil {
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
			Msg: fmt.Sprintf("tako.Webhook route must be a string constant — routes are read at analysis time, not run time; got %s",
				describeExpr(call.Args[0])),
			Rule: "const-route",
		})
		return nil
	}
	{
		path := route
		if i := strings.IndexByte(path, ' '); i >= 0 {
			path = path[i+1:]
		}
		if routes.IsReserved(path) {
			fail(&Error{
				Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
				Msg: fmt.Sprintf("route %q is inside %s, which tako reserves for the endpoints it injects "+
					"(session, sign-in, cron, signed URLs, push) — the framework answers that namespace "+
					"before this app's routes, so %s would never run; choose a path outside it",
					route, routes.Prefix, name.Name),
				Rule: "reserved-prefix",
			})
			return nil
		}
	}

	cfg, ok := configFields(dir, pkg, call.Args[2:], "Route", errs)
	if !ok {
		bad = true
	}
	forbidden := false
	if boolField(dir, pkg, cfg, "SignIn", "Route", errs) {
		forbidden = true
	}
	if _, set := fieldOf(cfg, "Allow"); set {
		forbidden = true
	}
	if boolField(dir, pkg, cfg, "Private", "Route", errs) {
		forbidden = true
	}
	if _, set := fieldOf(cfg, "MaxAge"); set {
		forbidden = true
	}
	if _, set := fieldOf(cfg, "Tool"); set {
		forbidden = true
	}
	if forbidden {
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, call.Pos()),
			Msg: fmt.Sprintf("tako.Webhook route %q cannot set SignIn, Allow, Private, MaxAge, or Tool — webhooks authenticate via provider signatures, not sessions",
				route),
			Rule: "webhook-route",
		})
	}

	idempotent := boolField(dir, pkg, cfg, "Idempotent", "Route", errs)
	rateLimitReqs := 0
	rateLimitWinSecs := 0
	if e, set := fieldOf(cfg, "RateLimit"); set {
		if rl, ok := configLit(dir, pkg, e, "RateLimit", errs); ok {
			if re, rset := fieldOf(rl, "Requests"); rset {
				if n, nok := constInt(pkg, re); nok && n > 0 {
					rateLimitReqs = n
				} else {
					fail(&Error{
						Pos:  relPos(dir, pkg.Fset, re.Pos()),
						Msg:  "tako.RateLimit.Requests must be a positive integer constant",
						Rule: "config-literal",
					})
				}
			}
			if we, wset := fieldOf(rl, "Window"); wset {
				if n, wok := constInt(pkg, we); wok && n >= int(time.Second) {
					rateLimitWinSecs = n / int(time.Second)
				} else {
					fail(&Error{
						Pos:  relPos(dir, pkg.Fset, we.Pos()),
						Msg:  "tako.RateLimit.Window must be a duration constant of at least 1s",
						Rule: "config-literal",
					})
				}
			}
		} else {
			bad = true
		}
	}
	if bad {
		return nil
	}

	reqRef, resRef := qualifiedSignature(pkg, call.Args[1])
	return &Handler{
		Kind:                   "webhook",
		Var:                    pkg.Name + "." + name.Name,
		Package:                pkg.PkgPath,
		Service:                pkg.Name,
		Route:                  route,
		ReqType:                "tako.WebhookReq",
		ReqRef:                 reqRef,
		ResRef:                 resRef,
		Idempotent:             idempotent,
		RateLimitRequests:      rateLimitReqs,
		RateLimitWindowSeconds: rateLimitWinSecs,
		Pos:                    relPos(dir, pkg.Fset, name.Pos()),
	}
}

func checkHandlerVar(ctor, dir string, pkg *packages.Package, name *ast.Ident, errs *ErrorList) bool {
	if name.Name == "_" {
		*errs = append(*errs, &Error{
			Pos:  relPos(dir, pkg.Fset, name.Pos()),
			Msg:  fmt.Sprintf("tako.%s must initialize a named package-level var — a blank identifier (_) cannot be registered by the generated service", ctor),
			Rule: "package-level",
		})
		return false
	}
	if !name.IsExported() {
		*errs = append(*errs, &Error{
			Pos:  relPos(dir, pkg.Fset, name.Pos()),
			Msg:  fmt.Sprintf("handler %s must be exported — the generated service registers it by name from outside the package; rename it %s", name.Name, strings.ToUpper(name.Name[:1])+name.Name[1:]),
			Rule: "package-level",
		})
		return false
	}
	return true
}

func extractRoute(ctor, dir string, pkg *packages.Package, name *ast.Ident, call *ast.CallExpr, policyVars map[types.Object]string, roleNames map[string][]string, errs *ErrorList) *Handler {
	var policyRoles []string
	if !checkHandlerVar(ctor, dir, pkg, name, errs) || len(call.Args) < 2 {
		return nil
	}
	bad := false
	fail := func(e *Error) { *errs = append(*errs, e); bad = true }

	route, err := constString(pkg, call.Args[0])
	if err != nil {
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
			Msg: fmt.Sprintf("tako.%s route must be a string constant — routes are read at analysis time, not run time; got %s",
				ctor, describeExpr(call.Args[0])),
			Rule: "const-route",
		})
		return nil
	}
	method, params := parseRoute(route)

	// /_tako/ is the framework's, and the generated service answers it
	// before this app's router is consulted. A route declared inside it
	// is not overridden — it is never reached at all, and a handler that
	// silently never runs is the worst way to learn this.
	{
		path := route
		if i := strings.IndexByte(path, ' '); i >= 0 {
			path = path[i+1:]
		}
		if routes.IsReserved(path) {
			fail(&Error{
				Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
				Msg: fmt.Sprintf("route %q is inside %s, which tako reserves for the endpoints it injects "+
					"(session, sign-in, cron, signed URLs, push) — the framework answers that namespace "+
					"before this app's routes, so %s would never run; choose a path outside it",
					route, routes.Prefix, name.Name),
				Rule: "reserved-prefix",
			})
			return nil
		}
	}

	// tako.Route carries the two settings that belong to ONE route.
	// Service-wide settings are not fields on it, so a route that tries
	// to size its service no longer compiles — the check that used to
	// live here (service-option) is the type now.
	cfg, ok := configFields(dir, pkg, call.Args[2:], "Route", errs)
	if !ok {
		bad = true
	}
	requiresAuth := boolField(dir, pkg, cfg, "SignIn", "Route", errs)
	private := boolField(dir, pkg, cfg, "Private", "Route", errs)
	policy := ""
	if e, set := fieldOf(cfg, "Allow"); set {
		if p, ok := resolvePolicy(dir, pkg, name.Name, e, policyVars, errs); ok {
			policy = p
			policyRoles = roleNames[p]
		} else {
			bad = true
		}
		// Allow IMPLIES SignIn, in the graph and not only in the docs: a
		// policy takes a User, so the generated mount needs the 401 gate
		// in front of it — and the existing rules that read RequiresAuth
		// (cache-signin above all) must see this route as authenticated.
		requiresAuth = true
		// A private route has no user to authorize: ingress is IAM, the
		// caller is another service, and no session rides the hop. The
		// pair can only ever refuse every call, so it is refused here
		// instead of at 3am.
		if private {
			fail(&Error{
				Pos: relPos(dir, pkg.Fset, e.Pos()),
				Msg: fmt.Sprintf("%s sets both Allow and Private — a policy authorizes a signed-in user, and a private route is reached by another service with no session, so every call would be refused; drop one",
					name.Name),
				Rule: "policy-private",
			})
		}
	}
	maxAge := 0
	if e, set := fieldOf(cfg, "MaxAge"); set {
		n, aok := constInt(pkg, e)
		secs := n / int(time.Second)
		if !aok || secs < 1 || secs > 31536000 {
			fail(&Error{
				Pos:  relPos(dir, pkg.Fset, e.Pos()),
				Msg:  "tako.Route.MaxAge takes a constant between 1s and a year — it is baked into the Cache-Control header at build time, not decided per request",
				Rule: "max-age",
			})
		}
		// A shared cache holding a signed-in page hands it to the next
		// visitor. This is refused rather than documented, because the
		// failure is invisible until someone reports seeing another
		// person's page.
		if requiresAuth {
			fail(&Error{
				Pos: relPos(dir, pkg.Fset, e.Pos()),
				Msg: fmt.Sprintf("%s sets MaxAge on a route that requires sign-in — a shared cache would serve one signed-in visitor's page to another; drop MaxAge, or drop SignIn",
					name.Name),
				Rule: "cache-signin",
			})
		}
		maxAge = secs
	}
	idempotent := boolField(dir, pkg, cfg, "Idempotent", "Route", errs)
	toolDesc := ""
	if te, tset := fieldOf(cfg, "Tool"); tset {
		if ts, tok := stringField(dir, pkg, cfg, "Tool", "Route", errs); tok {
			toolDesc = strings.TrimSpace(ts)
			if toolDesc == "" {
				fail(&Error{
					Pos:  relPos(dir, pkg.Fset, te.Pos()),
					Msg:  "tako.Route.Tool requires a non-empty description string",
					Rule: "config-literal",
				})
			} else if ctor != "API" {
				fail(&Error{
					Pos:  relPos(dir, pkg.Fset, te.Pos()),
					Msg:  fmt.Sprintf("%s sets Route.Tool on a tako.%s — MCP tools require JSON request/response endpoints (tako.API)", name.Name, ctor),
					Rule: "tool-api",
				})
			}
		} else {
			bad = true
		}
	}
	rateLimitReqs := 0
	rateLimitWinSecs := 0
	if e, set := fieldOf(cfg, "RateLimit"); set {
		if rl, ok := configLit(dir, pkg, e, "RateLimit", errs); ok {
			if re, rset := fieldOf(rl, "Requests"); rset {
				if n, nok := constInt(pkg, re); nok && n > 0 {
					rateLimitReqs = n
				} else {
					fail(&Error{
						Pos:  relPos(dir, pkg.Fset, re.Pos()),
						Msg:  "tako.RateLimit.Requests must be a positive integer constant",
						Rule: "config-literal",
					})
				}
			}
			if we, wset := fieldOf(rl, "Window"); wset {
				if n, wok := constInt(pkg, we); wok && n >= int(time.Second) {
					rateLimitWinSecs = n / int(time.Second)
				} else {
					fail(&Error{
						Pos:  relPos(dir, pkg.Fset, we.Pos()),
						Msg:  "tako.RateLimit.Window must be a duration constant of at least 1s",
						Rule: "config-literal",
					})
				}
			}
		} else {
			bad = true
		}
	}

	req, reqErr := reqStruct(pkg, call.Args[1])
	if reqErr != "" {
		fail(&Error{
			Pos:  relPos(dir, pkg.Fset, call.Args[1].Pos()),
			Msg:  reqErr,
			Rule: "unexported-req",
		})
		return nil
	}

	hasBlob := false
	for _, f := range req.fields {
		if f.isBlob() {
			hasBlob = true
		}
	}
	if hasBlob && (method == "GET" || method == "HEAD") {
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
			Msg: fmt.Sprintf("%s route %q cannot receive an upload — requests with tako.Blob fields need a non-GET route",
				method, route),
			Rule: "blob-binding",
		})
	}

	var bindings []Binding
	hasBody := false
	seenPath := map[string]bool{}
	for _, f := range req.fields {
		switch {
		case f.isBlob():
			formName := f.tag("form")
			if formName == "" {
				fail(&Error{
					Pos: relPos(dir, pkg.Fset, f.pos),
					Msg: fmt.Sprintf("tako.Blob field %s needs a form:\"…\" tag — blobs bind from multipart form fields",
						f.name),
					Rule: "blob-binding",
				})
				continue
			}
			bindings = append(bindings, Binding{Field: f.name, Kind: "blob", Name: formName, Type: "blob"})
		case f.tag("path") != "":
			param := f.tag("path")
			seenPath[param] = true
			if !contains(params, param) {
				fail(&Error{
					Pos: relPos(dir, pkg.Fset, f.pos),
					Msg: fmt.Sprintf("%s field %s is tagged path:%q but route %q has no {%s} parameter",
						req.name, f.name, param, route, param),
					Rule: "route-params",
				})
				continue
			}
			bindings = append(bindings, f.binding(dir, pkg, "path", param, fail))
		case f.tag("query") != "":
			bindings = append(bindings, f.binding(dir, pkg, "query", f.tag("query"), fail))
		case f.tag("form") != "":
			bindings = append(bindings, f.binding(dir, pkg, "form", f.tag("form"), fail))
		default:
			if hasBlob {
				fail(&Error{
					Pos: relPos(dir, pkg.Fset, f.pos),
					Msg: fmt.Sprintf("%s mixes a tako.Blob field with untagged field %s — when a blob is present every other field needs a path:/query:/form: tag",
						req.name, f.name),
					Rule: "blob-binding",
				})
				continue
			}
			if method == "GET" || method == "HEAD" {
				fail(&Error{
					Pos: relPos(dir, pkg.Fset, f.pos),
					Msg: fmt.Sprintf("%s route %q cannot bind a JSON body, but %s field %s has no path:/query: tag",
						method, route, req.name, f.name),
					Rule: "body-on-get",
				})
				continue
			}
			if ctor == "Page" {
				// Pages receive browser forms, never JSON bodies.
				fail(&Error{
					Pos: relPos(dir, pkg.Fset, f.pos),
					Msg: fmt.Sprintf("%s field %s has no path:/query:/form: tag — pages receive browser forms, not JSON bodies",
						req.name, f.name),
					Rule: "page-binding",
				})
				continue
			}
			hasBody = true
		}
	}
	for _, param := range params {
		if !seenPath[param] {
			fail(&Error{
				Pos: relPos(dir, pkg.Fset, call.Args[0].Pos()),
				Msg: fmt.Sprintf("route %q has path parameter {%s} but %s has no field tagged path:%q",
					route, param, req.name, param),
				Rule: "route-params",
			})
		}
	}
	resBlob := resIsBlob(pkg, call.Args[1])
	if toolDesc != "" && (hasBlob || resBlob) {
		if te, tset := fieldOf(cfg, "Tool"); tset {
			fail(&Error{
				Pos:  relPos(dir, pkg.Fset, te.Pos()),
				Msg:  fmt.Sprintf("%s sets Route.Tool on a blob endpoint — MCP tools require JSON request and response types", name.Name),
				Rule: "tool-api",
			})
		}
	}
	if bad {
		return nil
	}

	kind := "api"
	if ctor == "Page" {
		kind = "page"
	}
	toolSchema := ""
	if toolDesc != "" {
		toolSchema = buildToolSchema(req)
	}
	reqRef, resRef := qualifiedSignature(pkg, call.Args[1])
	return &Handler{
		Kind:                   kind,
		Var:                    pkg.Name + "." + name.Name,
		Package:                pkg.PkgPath,
		Service:                pkg.Name,
		Route:                  route,
		ReqType:                req.ref,
		ReqRef:                 reqRef,
		ResRef:                 resRef,
		Bindings:               bindings,
		HasBody:                hasBody,
		ResBlob:                resBlob,
		RequiresAuth:           requiresAuth,
		Policy:                 policy,
		PolicyRoles:            policyRoles,
		Private:                private,
		MaxAge:                 maxAge,
		Idempotent:             idempotent,
		RateLimitRequests:      rateLimitReqs,
		RateLimitWindowSeconds: rateLimitWinSecs,
		Tool:                   toolDesc,
		ToolSchema:             toolSchema,
		Pos:                    relPos(dir, pkg.Fset, name.Pos()),
	}
}

// checkPackageLevel reports handler and resource constructors called
// inside function bodies — declarations the analyzer would never see.
func checkPackageLevel(dir string, pkg *packages.Package, handlerLits []*ast.FuncDecl, errs *ErrorList) {
	scanBody := func(body *ast.BlockStmt) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ctor := sdkConstructor(pkg, call)
			spec, ok := Registry[ctor]
			if !ok || !spec.RejectLocalDecl {
				return true
			}
			if spec.IsHandler {
				*errs = append(*errs, &Error{
					Pos:  relPos(dir, pkg.Fset, call.Pos()),
					Msg:  fmt.Sprintf("tako.%s must initialize a package-level var — handlers declared inside functions are invisible to analysis", ctor),
					Rule: "package-level",
				})
			} else {
				*errs = append(*errs, &Error{
					Pos:  relPos(dir, pkg.Fset, call.Pos()),
					Msg:  fmt.Sprintf("tako.%s must initialize a package-level var — declarations inside functions are invisible to analysis", ctor),
					Rule: "package-level",
				})
			}
			return true
		})
	}
	for _, file := range pkg.Syntax {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			scanBody(fn.Body)
		}
	}
	for _, fd := range handlerLits {
		if fd.Body != nil {
			scanBody(fd.Body)
		}
	}
}

// reqInfo describes a handler's request struct.
type reqInfo struct {
	name   string  // display name, e.g. "GreetReq"
	ref    string  // how generated code references it, e.g. "GreetReq"; "" for struct{}
	fields []field // direct fields, source order
}

type field struct {
	name   string
	typ    types.Type
	rawTag reflect.StructTag
	pos    token.Pos
}

func (f field) tag(key string) string { return f.rawTag.Get(key) }

func (f field) isBlob() bool { return f.typ.String() == sdkPath+".Blob" }

// resIsBlob reports whether the handler's result type is tako.Blob.
func resIsBlob(pkg *packages.Package, fnExpr ast.Expr) bool {
	tv, ok := pkg.TypesInfo.Types[fnExpr]
	if !ok {
		return false
	}
	sig, ok := tv.Type.(*types.Signature)
	if !ok || sig.Results().Len() < 1 {
		return false
	}
	return sig.Results().At(0).Type().String() == sdkPath+".Blob"
}

// tagOf parses a raw struct-tag string.
func tagOf(raw string) reflect.StructTag { return reflect.StructTag(raw) }

// qualifiedSignature renders the handler's Req and Res types the way
// ANOTHER package's generated code references them — package-name
// qualified ("billing.ChargeReq"). Remote call stubs (§2.12) need both.
func qualifiedSignature(pkg *packages.Package, fnExpr ast.Expr) (reqRef, resRef string) {
	tv, ok := pkg.TypesInfo.Types[fnExpr]
	if !ok {
		return "", ""
	}
	sig, ok := tv.Type.(*types.Signature)
	if !ok || sig.Params().Len() < 2 || sig.Results().Len() < 1 {
		return "", ""
	}
	qual := func(p *types.Package) string { return p.Name() }
	return types.TypeString(sig.Params().At(1).Type(), qual),
		types.TypeString(sig.Results().At(0).Type(), qual)
}

// binding builds one Binding, checking the field's type is bindable.
func (f field) binding(dir string, pkg *packages.Package, kind, name string, fail func(*Error)) Binding {
	typ, ok := bindableTypes[f.typ.String()]
	switch {
	case !ok:
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, f.pos),
			Msg: fmt.Sprintf("field %s: %s:-tagged fields must be %s; got %s",
				f.name, kind, bindableList(kind), types.TypeString(f.typ, types.RelativeTo(pkg.Types))),
			Rule: "bind-type",
		})
		typ = "string"
	case typ == "[]string" && kind == "path":
		// A route segment is one value by construction, so []string
		// here is a shape the router can never produce.
		fail(&Error{
			Pos: relPos(dir, pkg.Fset, f.pos),
			Msg: fmt.Sprintf("field %s: path:-tagged fields cannot be []string — a route segment is one value; a field that repeats binds with query: or form:",
				f.name),
			Rule: "bind-type",
		})
		typ = "string"
	}
	return Binding{Field: f.name, Kind: kind, Name: name, Type: typ}
}

// reqStruct resolves the handler function's Req parameter. The error
// string is non-empty when the type can't be used by generated code.
func reqStruct(pkg *packages.Package, fnExpr ast.Expr) (reqInfo, string) {
	tv, ok := pkg.TypesInfo.Types[fnExpr]
	if !ok {
		return reqInfo{name: "the request struct"}, ""
	}
	sig, ok := tv.Type.(*types.Signature)
	if !ok || sig.Params().Len() < 2 {
		return reqInfo{name: "the request struct"}, ""
	}
	reqType := sig.Params().At(1).Type()

	info := reqInfo{name: "the request struct"}
	st, isStruct := reqType.Underlying().(*types.Struct)
	if named, ok := reqType.(*types.Named); ok {
		obj := named.Obj()
		info.name = obj.Name()
		info.ref = obj.Name()
		if obj.Pkg() != nil && obj.Pkg().Path() == sdkPath {
			info.ref = "tako." + obj.Name()
		}
		if isStruct && st.NumFields() > 0 && !obj.Exported() {
			return info, fmt.Sprintf(
				"request type %s must be exported — generated services construct it outside the package",
				obj.Name())
		}
	} else if isStruct && st.NumFields() > 0 {
		return info, "request type must be a named, exported struct (or struct{}) — generated services construct it outside the package"
	}
	if !isStruct {
		return info, ""
	}
	for i := range st.NumFields() {
		fv := st.Field(i)
		info.fields = append(info.fields, field{
			name:   fv.Name(),
			typ:    fv.Type(),
			rawTag: reflect.StructTag(st.Tag(i)),
			pos:    fv.Pos(),
		})
	}
	return info, ""
}

// parseRoute splits a net/http pattern into its method and path
// parameters.
func parseRoute(route string) (method string, params []string) {
	method = "GET"
	path := route
	if i := strings.IndexByte(route, ' '); i >= 0 {
		method = route[:i]
		path = strings.TrimSpace(route[i+1:])
	}
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
			name = strings.TrimSuffix(name, "...")
			if name != "" && name != "$" {
				params = append(params, name)
			}
		}
	}
	return method, params
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
