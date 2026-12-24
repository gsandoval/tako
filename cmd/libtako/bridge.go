package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tako "github.com/gsandoval/tako"
	"github.com/gsandoval/tako/internal/routes"
	"github.com/gsandoval/tako/pkg/runtime"
)

type bridgeRouteOpts struct {
	RequireAuth         bool   `json:"require_auth"`
	Policy              string `json:"policy"`
	CacheSec            int    `json:"cache_sec"`
	Idempotent          bool   `json:"idempotent"`
	RateLimitRequests   int    `json:"rate_limit_requests"`
	RateLimitWindowSecs int    `json:"rate_limit_window_sec"`
	Tool                string `json:"tool"`
	ToolSchema          string `json:"tool_schema"`
	ToolName            string `json:"tool_name"`
}

type bridgeInvokeFn func(ctxID uint64, method, urlPath, rawQuery string, body []byte) (status int, data []byte, errMsg string)

type bridgeRawReq struct {
	r *http.Request
}

type bridgeCtxData struct {
	ctx     context.Context
	r       *http.Request
	webhook *tako.WebhookReq
}

var (
	takoMux            = http.NewServeMux()
	hasReservedMounts  atomic.Bool
	mountSiteOnce      sync.Once
	registeredMCPTools []runtime.MCPToolSpec
	mcpToolsMu         sync.Mutex
	cronHandlersMu     sync.Mutex
	cronHandlers       = map[string]func(context.Context) error{}
	preparedSiteSets   sync.Map // setKey -> any (*runtime.siteSet)
	faultInjectMu      sync.Mutex
	faultInjectCounts  = map[string]int{}
)

func parseBridgeRouteOpts(raw string) bridgeRouteOpts {
	var out bridgeRouteOpts
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func buildHandlerOptions(opts bridgeRouteOpts, extra ...runtime.HandlerOption) []runtime.HandlerOption {
	var out []runtime.HandlerOption
	if opts.RequireAuth || opts.Policy != "" {
		out = append(out, runtime.RequireAuth())
	}
	if opts.Policy != "" {
		out = append(out, runtime.RequirePolicy(opts.Policy))
	}
	if opts.CacheSec > 0 {
		out = append(out, runtime.CacheFor(opts.CacheSec))
	}
	if opts.Idempotent {
		out = append(out, runtime.Idempotent())
	}
	if opts.RateLimitRequests > 0 && opts.RateLimitWindowSecs > 0 {
		out = append(out, runtime.WithRateLimit(opts.RateLimitRequests, opts.RateLimitWindowSecs))
	}
	out = append(out, extra...)
	return out
}

func bridgeMuxPattern(route string) string {
	if strings.HasSuffix(route, " /") {
		return route + "{$}"
	}
	return route
}

func bridgePathParams(route string) []string {
	pathStr := route
	if i := strings.IndexByte(route, ' '); i >= 0 {
		pathStr = strings.TrimSpace(route[i+1:])
	}
	var params []string
	for _, seg := range strings.Split(pathStr, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
			name = strings.TrimSuffix(name, "...")
			if name != "" && name != "$" {
				params = append(params, name)
			}
		}
	}
	return params
}

func normalizeBridgeHost(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(host, "[]")
}

func ctxHostBridge(id uint64) string {
	val, ok := ctxRegistry.Load(id)
	if !ok {
		return ""
	}
	switch v := val.(type) {
	case *bridgeCtxData:
		if tc, ok := v.ctx.(tako.Ctx); ok && tc.Request().Host != "" {
			return tc.Request().Host
		}
		if v.r != nil {
			return normalizeBridgeHost(v.r.Host)
		}
	case *http.Request:
		return normalizeBridgeHost(v.Host)
	case tako.Ctx:
		return v.Request().Host
	}
	return ""
}

func ctxHeaderBridge(id uint64, name string) string {
	val, ok := ctxRegistry.Load(id)
	if !ok {
		return ""
	}
	switch v := val.(type) {
	case *bridgeCtxData:
		if v.webhook != nil {
			if strings.EqualFold(name, "host") {
				return ctxHostBridge(id)
			}
			return v.webhook.Headers.Get(name)
		}
		if v.r != nil {
			h := v.r.Header.Get(name)
			if h == "" && strings.EqualFold(name, "host") {
				return normalizeBridgeHost(v.r.Host)
			}
			return h
		}
	case *http.Request:
		h := v.Header.Get(name)
		if h == "" && strings.EqualFold(name, "host") {
			return normalizeBridgeHost(v.Host)
		}
		return h
	}
	return ""
}

func bridgeHTTPError(status int, errMsg string) error {
	if errMsg == "" {
		errMsg = http.StatusText(status)
	}
	if status >= http.StatusInternalServerError {
		return errors.New(errMsg)
	}
	return tako.Errorf(status, "%s", errMsg)
}

func mountWebhookHandler(mux *http.ServeMux, pattern string, opts bridgeRouteOpts, invoke bridgeInvokeFn) {
	params := bridgePathParams(pattern)
	ep := tako.Webhook(pattern, func(ctx tako.Ctx, req tako.WebhookReq) error {
		ctxID := atomic.AddUint64(&ctxCounter, 1)
		ctxRegistry.Store(ctxID, &bridgeCtxData{ctx: ctx, webhook: &req})
		defer unregisterCtx(ctxID)

		method, rawPath, rawQuery := splitPatternForBridge(pattern)
		status, _, errMsg := invoke(ctxID, method, rawPath, rawQuery, req.Body)
		if status >= 400 {
			return bridgeHTTPError(status, errMsg)
		}
		return nil
	})
	handlerOpts := buildHandlerOptions(opts, runtime.WithPathParams(params...))
	mux.Handle(bridgeMuxPattern(pattern), runtime.WebhookHandler(ep, handlerOpts...))
}

func enforceBridgePolicy(ctx tako.Ctx, policy string) error {
	pol := strings.TrimSpace(policy)
	if pol == "" {
		return nil
	}
	u := ctx.User()
	if strings.TrimSpace(u.ID) == "" && strings.TrimSpace(u.Email) == "" {
		return tako.Errorf(http.StatusUnauthorized, "sign in required")
	}
	for _, r := range u.Roles {
		if strings.TrimSpace(r) == pol {
			return nil
		}
	}
	return tako.Errorf(http.StatusForbidden, "role %q required", pol)
}

func mountPageHandler(mux *http.ServeMux, pattern string, opts bridgeRouteOpts, invoke bridgeInvokeFn) {
	mux.Handle(bridgeMuxPattern(pattern), runtime.PageRawHandler(func(ctx tako.Ctx, r *http.Request) ([]byte, string, int, bool, string, error) {
		if err := enforceBridgePolicy(ctx, opts.Policy); err != nil {
			return nil, "", 0, false, "", err
		}
		ctxID := registerCtx(ctx, r)
		defer unregisterCtx(ctxID)

		var body []byte
		if r != nil && r.Body != nil {
			body, _ = io.ReadAll(io.LimitReader(r.Body, 4<<20))
		}
		method := http.MethodGet
		urlPath := "/"
		rawQuery := ""
		if r != nil {
			method = r.Method
			urlPath = r.URL.Path
			rawQuery = r.URL.RawQuery
		}
		status, data, errMsg := invoke(ctxID, method, urlPath, rawQuery, body)
		if status >= 400 {
			return nil, "", 0, false, "", bridgeHTTPError(status, errMsg)
		}
		trimmed := bytes.TrimSpace(data)
		if bytes.HasPrefix(trimmed, []byte("__tako_redirect:")) {
			parts := strings.SplitN(string(trimmed), ":", 3)
			if len(parts) == 3 {
				redirStatus := http.StatusSeeOther
				if parts[1] == "301" {
					redirStatus = http.StatusMovedPermanently
				}
				return nil, parts[2], redirStatus, false, "", nil
			}
		}
		ct := "text/html; charset=utf-8"
		if bytes.HasPrefix(trimmed, []byte("<?xml")) {
			ct = "application/xml; charset=utf-8"
		}
		return data, "", 0, false, ct, nil
	}, buildHandlerOptions(opts)...))
}

func mountBlobHandler(mux *http.ServeMux, pattern string, opts bridgeRouteOpts, invoke bridgeInvokeFn) {
	ep := tako.API(pattern, func(ctx tako.Ctx, req bridgeRawReq) (tako.Blob, error) {
		if err := enforceBridgePolicy(ctx, opts.Policy); err != nil {
			return tako.Blob{}, err
		}
		ctxID := registerCtx(ctx, req.r)
		defer unregisterCtx(ctxID)

		var body []byte
		if req.r != nil && req.r.Body != nil {
			body, _ = io.ReadAll(io.LimitReader(req.r.Body, 4<<20))
		}
		method := http.MethodGet
		urlPath := "/"
		rawQuery := ""
		if req.r != nil {
			method = req.r.Method
			urlPath = req.r.URL.Path
			rawQuery = req.r.URL.RawQuery
		}
		status, data, errMsg := invoke(ctxID, method, urlPath, rawQuery, body)
		if status >= 400 {
			return tako.Blob{}, bridgeHTTPError(status, errMsg)
		}
		ct := ""
		payload := data
		if bytes.HasPrefix(data, []byte("__tako_blob:")) {
			rest := data[len("__tako_blob:"):]
			if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
				ct = strings.TrimSpace(string(rest[:nl]))
				payload = rest[nl+1:]
			}
		}
		if ct == "" {
			ct = http.DetectContentType(payload)
		}
		sum := sha256.Sum256(payload)
		return tako.Blob{
			Reader:      bytes.NewReader(payload),
			ContentType: ct,
			Size:        int64(len(payload)),
			ETag:        fmt.Sprintf("%q", fmt.Sprintf("%x", sum)),
		}, nil
	})
	decode := func(r *http.Request) (bridgeRawReq, error) {
		return bridgeRawReq{r: r}, nil
	}
	mux.Handle(bridgeMuxPattern(pattern), runtime.BlobHandler(ep, decode, buildHandlerOptions(opts)...))
}

func mountSiteBridge(mux *http.ServeMux, dir string, optsJSON string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	clean := strings.TrimPrefix(filepath.Clean(dir), "./")
	mountSiteOnce.Do(func() {
		var siteOpts runtime.SiteOptions
		if strings.TrimSpace(optsJSON) != "" {
			var cfg struct {
				SPA         bool              `json:"spa"`
				TrustedHTML bool              `json:"trusted_html"`
				NotFound    string            `json:"not_found"`
				Redirects   map[string]string `json:"redirects"`
			}
			if json.Unmarshal([]byte(optsJSON), &cfg) == nil {
				siteOpts.SPA = cfg.SPA
				siteOpts.TrustedHTML = cfg.TrustedHTML
				siteOpts.NotFound = cfg.NotFound
				siteOpts.Redirects = cfg.Redirects
			}
		}
		fsys := os.DirFS(clean)
		runtime.RegisterSiteTemplates(fsys, siteOpts)
		mux.Handle("/", runtime.SiteHandler(fsys, siteOpts))
	})
}

func splitPatternForBridge(pattern string) (method, urlPath, rawQuery string) {
	method = http.MethodPost
	urlPath = pattern
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		method = strings.TrimSpace(pattern[:i])
		urlPath = strings.TrimSpace(pattern[i+1:])
	}
	if q := strings.IndexByte(urlPath, '?'); q >= 0 {
		rawQuery = urlPath[q+1:]
		urlPath = urlPath[:q]
	}
	return method, urlPath, rawQuery
}

// overlayFS layers in-memory file contents over an optional base fs.FS.
type overlayFS struct {
	base    fs.FS
	entries map[string]string
}

func (o *overlayFS) Open(name string) (fs.File, error) {
	clean := strings.TrimPrefix(path.Clean(name), "/")
	if clean == "." {
		clean = "."
	}
	if content, ok := o.entries[clean]; ok {
		return &memFile{name: path.Base(clean), content: content}, nil
	}
	// Synthesize directory listing when ReadDir walks templates/
	if clean == "." || o.hasDirPrefix(clean) {
		return &memDir{fsys: o, dir: clean}, nil
	}
	if o.base != nil {
		return o.base.Open(clean)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (o *overlayFS) hasDirPrefix(dir string) bool {
	prefix := dir + "/"
	for k := range o.entries {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	if o.base != nil {
		if info, err := fs.Stat(o.base, dir); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

type memFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi memFileInfo) Name() string       { return fi.name }
func (fi memFileInfo) Size() int64        { return fi.size }
func (fi memFileInfo) Mode() fs.FileMode  { if fi.dir { return fs.ModeDir | 0o555 }; return 0o444 }
func (fi memFileInfo) ModTime() time.Time { return time.Time{} }
func (fi memFileInfo) IsDir() bool        { return fi.dir }
func (fi memFileInfo) Sys() any           { return nil }

type memFile struct {
	name    string
	content string
	offset  int64
}

func (f *memFile) Stat() (fs.FileInfo, error) {
	return memFileInfo{name: f.name, size: int64(len(f.content))}, nil
}
func (f *memFile) Read(p []byte) (int, error) {
	if f.offset >= int64(len(f.content)) {
		return 0, io.EOF
	}
	n := copy(p, f.content[f.offset:])
	f.offset += int64(n)
	return n, nil
}
func (f *memFile) Close() error { return nil }

type memDir struct {
	fsys   *overlayFS
	dir    string
	offset int
}

func (d *memDir) Stat() (fs.FileInfo, error) {
	return memFileInfo{name: path.Base(d.dir), dir: true}, nil
}
func (d *memDir) Read([]byte) (int, error) { return 0, io.EOF }
func (d *memDir) Close() error             { return nil }

func (d *memDir) ReadDir(n int) ([]fs.DirEntry, error) {
	seen := map[string]fs.DirEntry{}
	if d.fsys.base != nil {
		if entries, err := fs.ReadDir(d.fsys.base, d.dir); err == nil {
			for _, e := range entries {
				seen[e.Name()] = e
			}
		}
	}
	prefix := d.dir + "/"
	if d.dir == "." {
		prefix = ""
	}
	for k, v := range d.fsys.entries {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			sub := rest[:slash]
			seen[sub] = fs.FileInfoToDirEntry(memFileInfo{name: sub, dir: true})
		} else {
			seen[rest] = fs.FileInfoToDirEntry(memFileInfo{name: rest, size: int64(len(v))})
		}
	}
	var all []fs.DirEntry
	for _, e := range seen {
		all = append(all, e)
	}
	if d.offset >= len(all) {
		if n <= 0 {
			return nil, nil
		}
		return nil, io.EOF
	}
	end := len(all)
	if n > 0 && d.offset+n < end {
		end = d.offset + n
	}
	res := all[d.offset:end]
	d.offset = end
	return res, nil
}

// prepareSiteSetBridge parses overlay templates combined with baseDir into an
// immutable prepared template set stored under setKey.
func prepareSiteSetBridge(setKey, baseDir, overlayJSON string) string {
	var overlay map[string]string
	if strings.TrimSpace(overlayJSON) != "" {
		if err := json.Unmarshal([]byte(overlayJSON), &overlay); err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": "invalid overlay_json: " + err.Error()})
			return string(b)
		}
	}
	normalized := make(map[string]string, len(overlay))
	for k, v := range overlay {
		normalized[strings.TrimPrefix(path.Clean(k), "/")] = v
	}
	var base fs.FS
	if strings.TrimSpace(baseDir) != "" {
		base = os.DirFS(strings.TrimPrefix(filepath.Clean(baseDir), "./"))
	}
	set, err := runtime.PrepareSiteSet(&overlayFS{base: base, entries: normalized})
	if err != nil {
		resp := map[string]any{"ok": false, "error": err.Error()}
		var te *tako.TemplateErrors
		if errors.As(err, &te) {
			resp["errors"] = te.Failed
		}
		b, _ := json.Marshal(resp)
		return string(b)
	}
	preparedSiteSets.Store(setKey, set)
	return `{"ok":true}`
}

func renderSiteSetBridge(ctx context.Context, setKey, tmplName string, withLayout bool, viewModelJSON string) (string, error) {
	set, ok := preparedSiteSets.Load(setKey)
	if !ok {
		return "", fmt.Errorf("prepared template set %q not found", setKey)
	}
	var model any = map[string]any{}
	if strings.TrimSpace(viewModelJSON) != "" {
		dec := json.NewDecoder(strings.NewReader(viewModelJSON))
		dec.UseNumber()
		if err := dec.Decode(&model); err != nil {
			return "", fmt.Errorf("invalid view_model_json: %w", err)
		}
		model = normalizeJSONNumbers(model)
	}
	out, err := runtime.RenderSiteSet(ctx, set, tmplName, withLayout, model)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// normalizeJSONNumbers converts json.Number values recursively to int64 (when
// integer) or float64 so Go html/template integer comparisons (eq/ne/lt/gt)
// behave identically to typed Go structs.
func normalizeJSONNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := string(x)
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return s
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeJSONNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeJSONNumbers(val)
		}
		return out
	default:
		return v
	}
}

func buildReservedMuxIfNeeded(hasAuth bool, providersCSV string, hasBucket bool, hasCron bool, siteDir, siteOptsJSON string) http.Handler {
	if hasAuth {
		hasReservedMounts.Store(true)
		var prov []string
		for _, p := range strings.Split(providersCSV, ",") {
			if p = strings.TrimSpace(p); p != "" {
				prov = append(prov, p)
			}
		}
		if len(prov) == 0 {
			prov = []string{"google"}
		}
		takoMux.Handle(routes.PatternSession, runtime.SessionHandler(prov...))
		takoMux.Handle(routes.PatternSignOut, runtime.SignOutHandler())
		takoMux.Handle(routes.PatternSignIn, runtime.SignInPage(prov...))
	}
	if hasBucket {
		hasReservedMounts.Store(true)
		takoMux.Handle(routes.PatternSigned, runtime.SignedURLHandler())
	}
	if hasCron {
		hasReservedMounts.Store(true)
		takoMux.Handle(routes.PatternCron, runtime.CronDispatch())
	}
	mcpToolsMu.Lock()
	tools := append([]runtime.MCPToolSpec(nil), registeredMCPTools...)
	mcpToolsMu.Unlock()
	if len(tools) > 0 {
		hasReservedMounts.Store(true)
		takoMux.Handle(routes.PatternMCP, runtime.MCPHandler(globalMux, tools...))
	}
	if siteDir != "" {
		mountSiteBridge(globalMux, siteDir, siteOptsJSON)
	}
	var root http.Handler = globalMux
	if hasReservedMounts.Load() {
		root = runtime.Reserved(takoMux, globalMux)
	}
	if hasAuth {
		root = runtime.WithDevBar(root)
	}
	return root
}

func injectFault(backend string) error {
	faultInjectMu.Lock()
	defer faultInjectMu.Unlock()
	if n := faultInjectCounts[backend]; n > 0 {
		faultInjectCounts[backend] = n - 1
		return fmt.Errorf("injected fault on %s", backend)
	}
	return nil
}

// sanitizeURLForTest unused guard helper kept minimal.
var _ = url.Values{}
