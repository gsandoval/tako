# cfire (`ext:tako`) — native C++23 systems SDK

Tako supports writing services in **[cfire](https://cfire.memo.engineer)** (`.cf`), compiling [1-to-1 ISO C++23](https://cfire.memo.engineer/guide.html#chapter-1)
business logic ([Systems Landscape](https://cfire.memo.engineer/#landscape) · [Performance & Comparison Matrix](https://cfire.memo.engineer/#benchmarks) · [Stdlib Catalog](https://cfire.memo.engineer/reference.html) · [GitHub](https://github.com/gsandoval/cfire)) into a single binary linked against Tako's Go runtime
and cloud backends via a static C-archive bridge (`libtako.a`).

## Declare

Import `"ext:tako"` and declare resources and handlers as top-level
package bindings (from [examples/cfire-shortlink](../../examples/cfire-shortlink/shortlink.cf)
and [examples/cfire-gallery](../../examples/cfire-gallery/gallery.cf)):

**Go**
```go
package shortlink

import "github.com/gsandoval/tako"

var (
    links   = tako.Entity[Link]("links")
    clicks  = tako.Queue[ClickEvent]("clicks")
    hotURLs = tako.Cache[string]("hot-urls", 5*time.Minute)
    assets  = tako.Bucket("assets")
    uploads = tako.Counter("uploads_total")

    CreateLink   = tako.API("POST /links", createLink)
    GetLink      = tako.API("GET /links/{code}", getLink)
    ProcessClick = tako.Worker(clicks, processClick)
    PruneExpired = tako.Cron("0 * * * *", pruneExpired)
)
```

**cfire**
```cfire
package shortlink

import "ext:tako"

Links   := tako.entity[Link]("links")
Clicks  := tako.queue[ClickEvent]("clicks")
HotUrls := tako.cache[str]("hot-urls")
Assets  := tako.bucket("assets")
Uploads := tako.counter("uploads_total")

pub CreateLink   := tako.api("POST /links", create_link)
pub GetLink      := tako.api(`GET /links/{code}`, get_link)
pub ProcessClick := tako.worker(Clicks, process_click)
pub PruneExpired := tako.cron("0 * * * *", prune_expired)
```

Supported constructors mirror the Go SDK:
- **Stateful & observability resources:** `tako.entity[T](name)`, `tako.bucket(name)`, `tako.disk(name [, opts])`, `tako.queue[T](name)`, `tako.topic[T](name)`, `tako.job[T](name)`, `tako.cache[T](name)`, `tako.lock(name)`, `tako.secret(name)`, `tako.counter(name)`, `tako.histogram(name)`, `tako.site(dir)`, `tako.service(...)`, `tako.auth(...)`, `tako.role(name)`, `tako.alert(...)`, `tako.alert_email(...)`.
- **Handlers:** `tako.api(route, fn [, opts])`, `tako.page(route, fn [, opts])`, `tako.webhook(route, fn [, opts])`, `tako.worker(queue_var, fn)`, `tako.subscribe(topic_var, fn)`, `tako.cron(schedule, fn)`, `tako.runner(job_var, fn)`, `tako.singleton(fn)`.

```mermaid
flowchart LR
    subgraph CfireBin["Native Service Binary (C++23 + libtako.a)"]
        Handler["User .cf Handler\n(fn(ctx: tako.Ctx, req: Req) -> Res!)"]
        Generated[".tako/gen/{svc}/main.cf\n(JSON/Path/Query/Form Binder)"]
        Header["sdk/cfire/include/tako.hpp\n(RAII wrappers + tako_buf_t)"]
        Cgo["cmd/libtako C-ABI Exports\n(tako_entity_*, tako_queue_*, tako_serve)"]
        Backends["Tako Go Runtime\n(Local bbolt/channels or GCP Datastore/PubSub/GCS)"]
    end

    Cgo -->|"Dispatch callback"| Generated
    Generated -->|"Typed call"| Handler
    Handler -->|"Resource ops"| Header
    Header -->|"extern C call"| Cgo
    Cgo --> Backends
```

## Use

Handlers take `ctx: tako.Ctx` as their first parameter and return a
[fallible result `Res!`](https://cfire.memo.engineer/guide.html#chapter-6) (or `void!` / `bool!` for async workers and cron jobs), using [compile-time struct tags](https://cfire.memo.engineer/guide.html#chapter-5) for request binding and entity indexing:

**Go**
```go
func createLink(ctx tako.Ctx, req CreateLinkReq) (Link, error) {
    if req.URL == "" {
        return Link{}, tako.Errorf(400, "url is required")
    }
    link := Link{
        Code:      "cfire1",
        URL:       req.URL,
        OwnerID:   "anon",
        Clicks:    0,
        CreatedAt: ctx.Now().Unix(),
    }
    if err := links.Put(ctx, link); err != nil {
        return Link{}, err
    }
    hotURLs.Put(ctx, link.Code, link.URL)
    _ = clicks.Publish(ctx, ClickEvent{Code: link.Code, TsUnix: link.CreatedAt})
    return link, nil
}

func getLink(ctx tako.Ctx, req GetLinkReq) (Link, error) {
    if url, ok := hotURLs.Get(ctx, req.Code); ok {
        return Link{Code: req.Code, URL: url}, nil
    }
    return links.Get(ctx, req.Code)
}
```

**cfire**
```cfire
fn create_link(ctx: tako.Ctx, req: CreateLinkReq) -> Link! {
    if req.url == "" {
        return Err(tako.bad_request("url is required"))
    }
    link := Link{
        code:       "cfire1",
        url:        req.url,
        owner_id:   "anon",
        clicks:     0,
        created_at: ctx.now_unix(),
    }
    try Links.put(ctx, link)
    try HotUrls.set(ctx, link.code, link.url, 3600)
    try Clicks.publish(ctx, ClickEvent{code: link.code, ts_unix: link.created_at})
    return link
}

fn get_link(ctx: tako.Ctx, req: GetLinkReq) -> Link! {
    if cached := HotUrls.get(ctx, req.code); cached.has_value() {
        return Link{code: req.code, url: cached.value()}
    }
    opt := try Links.get(ctx, req.code)
    if !opt.has_value() {
        return Err(tako.not_found("link not found"))
    }
    return opt.value()
}
```

### Handle operations

- **Entity (`tako.entity[T]`):** `.get(ctx, id) -> T?!`, `.put(ctx, val) -> void!`, `.remove(ctx, id) -> void!`, `.query() -> Query[T]` (`.where(field, op, val)`, `.order_by(field)`, `.limit(n)`, `.all(ctx) -> []T!`), `.tx(ctx, |tx| -> void!)`.
- **Bucket (`tako.bucket`):** `.put(ctx, key, data, content_type) -> void!`, `.get(ctx, key) -> bytes!`, `.remove(ctx, key) -> void!`, `.signed_url(ctx, key, method, ttl_sec) -> str!`.
- **Disk (`tako.disk`):** `.read_file(ctx, path) -> bytes!`, `.write_file(ctx, path, data) -> void!`, `.path(ctx, rel) -> str!`, `.remove(ctx, path) -> void!`, `.mkdir_all(ctx, path) -> void!`.
- **Queue & Topic (`tako.queue[T]`, `tako.topic[T]`):** `.publish(ctx, msg) -> void!`.
- **Cache (`tako.cache[T]`):** `.get(ctx, key) -> T?`, `.set(ctx, key, val, ttl_sec) -> void!`, `.remove(ctx, key) -> void!`.
- **Lock (`tako.lock`):** `.with_lease(ctx, ttl_sec, || -> void!) -> void!`.
- **Secret (`tako.secret`):** `.get(ctx) -> str!`.
- **Metrics (`tako.counter`, `tako.histogram`):** `.inc(delta)`, `.observe(value)`.

## Local

When a directory contains `.cf` files and no `go.mod`, Tako switches
automatically to its cfire pipeline:
1. **Analysis:** `pkg/analyzer` invokes `cfire outline --json` to extract structs, field tags, global declarations, and functions into `AppGraph`.
2. **Codegen:** `pkg/codegen` writes `.tako/gen/<service>/main.cf` and `.tako/gen/<service>/harness/tako_harness.cf`.
3. **Runtime Bridge:** `pkg/build.EnsureLibTako` compiles [cmd/libtako/main.go](../../cmd/libtako/main.go) via `go build -buildmode=c-archive` into `.tako/lib/libtako-<goos>-<goarch>.a` and passes `--link-lib` and `--include` ([sdk/cfire/include](../../sdk/cfire/include/tako.hpp)) to `cfire build`.

Memory across the C-ABI boundary is managed deterministically through
`tako_buf_t` value buffers and `tako_c_free` RAII wrappers in
`tako.hpp`.

## Cloud

`tako build` and `tako deploy` cross-compile each generated cfire
service with `cfire build --target=x86_64-linux-gnu` linked against
`libtako-linux-amd64.a`. Because C++23 binaries and cgo archives link
dynamically against `glibc`, `libpthread`, and `libstdc++`, cfire
services layer onto `gcr.io/distroless/cc-debian12:nonroot` instead of
`static-debian12:nonroot`. Image layers are stamped with deterministic
epoch timestamps (`time.Unix(0, 0)`), and Cloud Run, Datastore indexes,
Pub/Sub subscriptions, and least-privilege IAM reconcile identically to
Go services.

## Test it

`tako test` discovers `*_test.cf` files in the module directory and
invokes `cfire test <file> --link-lib <libtako.a> --include <sdk_dir>`,
giving tests full in-process access to `tako.TestApp` (HTTP request
injection, `drain()` for async queues, and isolated per-test local
state).

## Errors you'll meet

The cfire analyzer enforces the same core structural rules and rule IDs
as the Go analyzer (see [errors.md](errors.md)):

- **`tako/const-name`** — A resource name or route pattern passed to a
  `tako.*` constructor is empty or not a string literal (see
  [entity.md](entity.md)).
- **`tako/entity-id`** — An entity struct has no field tagged
  `entity:"id"`, multiple fields tagged `entity:"id"`, or an ID field
  whose type is not `str` (see [entity.md](entity.md)).
- **`tako/route-params`** — A `{param}` placeholder in an API/Page
  route pattern has no matching `path:"param"` field on the request
  struct, or a `path:"param"` struct field does not appear in the route
  pattern (see [api.md](api.md)).

## Not yet

- Cross-service typed RPC stub generation (`Endpoint.Call` across
  separate packages) is currently Go-only.
- **Template & page parity:** `tako.page`, `tako.webhook`, `tako.Blob`,
  multi-domain `tako.service`, `tako.prepare_site_set` / `tako.render_site_set`
  (Go `html/template` + automatic `{{ csrf }}`), `ctx.host()`, and OAuth 2.1
  (`oauth: true`) are supported through `libtako.a`.
