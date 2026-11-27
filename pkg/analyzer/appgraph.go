// Package analyzer loads a Tako module via go/packages and go/types and
// produces its AppGraph: the resources, handlers, usage edges, and service
// partitioning that drive code generation and provisioning.
package analyzer

// AppGraph is the analyzer's output: everything the generators and the
// provisioner need to know about an app, derived from its source.
type AppGraph struct {
	// Module is the Go module path of the analyzed app.
	Module string `json:"module"`
	// Services is the derived service partitioning (package = service).
	Services []Service `json:"services"`
	// Resources are the declared resource vars, in source order.
	Resources []Resource `json:"resources"`
	// Handlers are the declared handler vars, in source order.
	Handlers []Handler `json:"handlers"`
	// Edges are resource-usage and service-call edges.
	Edges []Edge `json:"edges"`
	// Roles are the declared tako.Role names, in source order, deduped.
	// The generated main hands them to the runtime so the dev sign-in
	// page can offer them: there is no Identity Platform on a laptop to
	// hold a claim, so locally a role is something you tick.
	Roles []string `json:"roles,omitempty"`
}

// appendUnique adds s to out unless it is already there. Roles are
// deduped because two packages may name the same one, and the dev page
// should offer it once.
func appendUnique(out []string, s string) []string {
	for _, have := range out {
		if have == s {
			return out
		}
	}
	return append(out, s)
}

// Service is one deployable unit. Within a package, API/Page/Cron handlers
// deploy together as that package's service; each worker and subscriber
// gets its own.
type Service struct {
	// Name is the service's stable identity.
	Name string `json:"name"`
	// Package is the import path of the Go package the service comes from.
	Package string `json:"package"`
	// Handlers lists the vars (package-qualified) that run in this service.
	Handlers []string `json:"handlers"`
	// Profile is the service's scaling profile: "default", "latency", or
	// "batch".
	Profile string `json:"profile"`
	// Job marks a deployable that provisions as a Cloud Run JOB (a
	// tako.Runner), not a service: no routes, no ingress, no
	// request timeout.
	Job bool `json:"job,omitempty"`
	// Singleton marks a min=1/max=1 service running a lease-guarded
	// loop (tako.Singleton).
	Singleton bool `json:"singleton,omitempty"`
	// Footprint is the service's explicit compute override
	// (WithFootprint), inherited from its handlers like Profile. Zero
	// fields inherit the profile's value; the provisioner resolves the
	// pair via ProfileKnobs.
	Footprint *Footprint `json:"footprint,omitempty"`
	// Traffic is the service's explicit request-facing override
	// (WithTraffic), projected like Footprint.
	Traffic *Traffic `json:"traffic,omitempty"`
	// Domain is the custom domain the service answers on (WithDomain),
	// inherited from its handlers or its site the way Profile is. Empty
	// means the generated run.app URL is the only address.
	Domain string `json:"domain,omitempty"`
	// Domains lists all custom domains the service answers on (union of
	// ServiceConfig.Domain and ServiceConfig.Domains). Kept alongside
	// Domain so existing graphs and single-domain tooling stay compatible.
	Domains []string `json:"domains,omitempty"`
}

// AllDomains returns the deduplicated slice of custom domains declared on s
// (covering both Domains and single-domain Domain), or nil if none.
func (s Service) AllDomains() []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range s.Domains {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if s.Domain != "" && !seen[s.Domain] {
		out = append([]string{s.Domain}, out...)
	}
	return out
}

// Footprint mirrors tako.Footprint into the graph: the fields a handler
// pinned explicitly. Zero means "inherit from the profile".
type Footprint struct {
	CPU          int    `json:"cpu,omitempty"`
	Memory       string `json:"memory,omitempty"`
	Concurrency  int    `json:"concurrency,omitempty"`
	MinInstances int    `json:"min_instances,omitempty"`
	MaxInstances int    `json:"max_instances,omitempty"`
	// CPUAlwaysOn mirrors tako.Toggle: 0 inherit, 1 on, 2 off.
	CPUAlwaysOn int `json:"cpu_always_on,omitempty"`
	// StartupBoost mirrors tako.Toggle: extra CPU until the instance is
	// serving (Cloud Run v2 startupCpuBoost).
	StartupBoost int `json:"startup_boost,omitempty"`
}

// Traffic mirrors tako.Traffic into the graph: how requests reach a
// service and how long they may stay. Zero means "inherit".
type Traffic struct {
	// TimeoutSeconds caps one unit of work: a request for a service, a
	// task for a job.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// SessionAffinity mirrors tako.Toggle: 0 inherit, 1 on, 2 off.
	SessionAffinity int `json:"session_affinity,omitempty"`
	// HTTP2 mirrors tako.Toggle: keep HTTP/2 to the instance instead of
	// letting the edge downgrade it (Cloud Run v2 port name "h2c").
	HTTP2 int `json:"http2,omitempty"`
}

// Resource is one declared resource var.
type Resource struct {
	// Kind is the constructor: "bucket", "entity", "cache", "queue",
	// "topic", "lock", "secret", "auth", "site", "job", "counter",
	// "histogram". ("job" is the declared tako.Job carrier — its
	// deployable is the Service marked Job.)
	Kind string `json:"kind"`
	// Name is the constant name passed to the constructor — the resource's
	// stable identity.
	Name string `json:"name"`
	// Var is the declaring var, package-qualified.
	Var string `json:"var"`
	// Package is the import path of the declaring package.
	Package string `json:"package"`
	// Type is the payload type for generic resources (Entity, Cache,
	// Queue, Topic, Job), empty otherwise.
	Type string `json:"type,omitempty"`
	// ChannelKind is Google's notification-channel type for a "channel"
	// resource: email, google_chat, webhook_tokenauth, pubsub.
	ChannelKind string `json:"channel_kind,omitempty"`
	// Target is a channel's destination — an address, a space, a URL, or
	// the declared topic name for a pubsub channel.
	Target string `json:"target,omitempty"`
	// Condition is the constructor an "alert" resource was built with
	// (Above, Absent, DeadLettered, CronMissed, …).
	Condition string `json:"condition,omitempty"`
	// Alert carries the condition's parameters, LOGICALLY: which
	// declaration is watched and how, never a metric type or a physical
	// name. The provisioner maps those, because only it knows the env
	// prefix and the deployed service names — the same split every other
	// kind already follows.
	Alert *AlertCondition `json:"alert,omitempty"`
	// Channels are the declared channel vars an alert notifies.
	Channels []string `json:"channels,omitempty"`
	// Indexes are the entity fields the app actually queries
	// (Where/OrderBy call sites), in struct declaration order — the
	// derived index set.
	Indexes []string `json:"indexes,omitempty"`
	// TTLField is the marshaled JSON property name of the entity's
	// optional entity:"ttl" time.Time field, used to configure
	// Firestore/Datastore native TTL garbage collection.
	TTLField string `json:"ttl_field,omitempty"`
	// BlobBuckets are the bucket names linked to this entity via
	// entity:"blob:<bucket>" struct tags, used to derive storage
	// cleanup grants and cascade object deletions.
	BlobBuckets []string `json:"blob_buckets,omitempty"`
	// Composites are the derived Datastore composite indexes, one
	// tuple PER QUERY SHAPE (grouped per function): filter fields
	// first (struct order, ascending), then OrderBy fields in call
	// order with a "-" prefix for descending. Empty when
	// single-property indexes suffice. Grouping per function can
	// over-index a function running two separate queries; it never
	// under-indexes a shape (the aggregate-per-entity scheme this
	// replaced did — shop, R0).
	Composites [][]string `json:"composites,omitempty"`
	// CompositeSources runs parallel to Composites: the position of the
	// query each tuple was derived from, as "app.go:385 readyPhotos".
	// It is annotation, never identity — the deploy plan prints it so a
	// reader can tell an index against the code that asks for it, which
	// is what nobody could do when RC1's missing index shipped.
	//
	// The pairing is established in analyzer.go, where the tuple and its
	// source are one value through the sort and are unzipped only on
	// the way out. Sorting the two slices separately shifted every note
	// of every entity whose walk order differed from its sorted order
	// (FL9); pinned by TestEachCompositeKeepsItsOwnSource.
	CompositeSources []string `json:"composite_sources,omitempty"`
	// Delivery is a queue's or topic's WithDelivery contract; zero
	// fields inherit the framework defaults. RateLimit above zero
	// routes the queue through Cloud Tasks (only a broker with a cap
	// can enforce one).
	RateLimit         int `json:"rate_limit,omitempty"`
	MaxAttempts       int `json:"max_attempts,omitempty"`
	MinBackoffSeconds int `json:"min_backoff_seconds,omitempty"`
	MaxBackoffSeconds int `json:"max_backoff_seconds,omitempty"`
	// Delayed marks a queue with at least one WithDelay publish site —
	// delayed delivery routes through Cloud Tasks in the cloud.
	Delayed bool `json:"delayed,omitempty"`
	// Site configuration (Kind "site"): the served directory, optional
	// frontend build (command + output dir), the dev-proxy URL, the SPA
	// fallback, and permanent redirects.
	Dir      string `json:"dir,omitempty"`
	Build    string `json:"build,omitempty"`
	BuildOut string `json:"build_out,omitempty"`
	DevProxy string `json:"dev_proxy,omitempty"`
	SPA      bool   `json:"spa,omitempty"`
	// TrustedHTML is the markdown posture opt-out (WithTrustedHTML):
	// raw HTML in markdown passes through unsanitized.
	TrustedHTML bool `json:"trusted_html,omitempty"`
	// NotFound is the page a 404 renders — a template name under
	// templates/, or a static file in the site directory.
	NotFound string `json:"not_found,omitempty"`
	// Domain and Domains are ServiceConfig domain claims (Kind "service");
	// applyDomains projects them onto the declaring package's app service.
	Domain  string   `json:"domain,omitempty"`
	Domains []string `json:"domains,omitempty"`
	// Profile and Footprint are a service declaration's scaling claims
	// (Kind "service"), projected like the handler-level ones.
	Profile   string     `json:"profile,omitempty"`
	Footprint *Footprint `json:"footprint,omitempty"`
	Traffic   *Traffic   `json:"traffic,omitempty"`
	// Providers are the sign-in providers of an auth declaration
	// ("google", "email").
	Providers []string       `json:"providers,omitempty"`
	OAuth     bool           `json:"oauth,omitempty"`
	Redirects []SiteRedirect `json:"redirects,omitempty"`
	// Config holds key/value configuration for resources such as Disk
	// ("readonly", "ephemeral", "size_limit") and Docs ("public", "level").
	Config map[string]string `json:"config,omitempty"`
	// DocsSlices are the enabled documentation slices on a Kind "docs"
	// resource ("apis", "architecture", "footprints", "permissions",
	// "resources", "roles", "schedules").
	DocsSlices []string `json:"docs_slices,omitempty"`
	// Pos is the declaration position as path:line:col.
	Pos string `json:"pos"`
}

// SiteRedirect is one permanent site redirect (WithRedirect).
type SiteRedirect struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Handler is one declared handler var.
type Handler struct {
	// Kind is the constructor: "api", "page", "worker", "subscribe",
	// "job", "cron", "singleton".
	Kind string `json:"kind"`
	// Var is the declaring var, package-qualified.
	Var string `json:"var"`
	// FuncName is the underlying handler function name (used by cfire codegen
	// when distinct from Var so generated wrappers call the typed pub fn directly).
	FuncName string `json:"func_name,omitempty"`
	// Package is the import path of the declaring package.
	Package string `json:"package"`
	// Service is the name of the Service the handler runs in.
	Service string `json:"service"`
	// Route is the method-and-pattern route for API/Page handlers.
	Route string `json:"route,omitempty"`
	// Schedule is the schedule for Cron handlers.
	Schedule string `json:"schedule,omitempty"`
	// Parallel is a Runner's RunnerConfig.Parallel fan-out (0 = one task).
	Parallel int `json:"parallel,omitempty"`
	// Retries is a Runner's RunnerConfig.Attempts claim (0 = Cloud Run's 3).
	Retries int `json:"retries,omitempty"`
	// Profile is the handler's WithProfile claim ("latency", "batch";
	// empty = default). The service inherits it — mixed claims within
	// one service are an analysis error.
	Profile string `json:"profile,omitempty"`
	// Traffic is the handler's WithTraffic claim, projected like
	// Footprint.
	Traffic *Traffic `json:"traffic,omitempty"`
	// Footprint is the handler's WithFootprint claim; the service
	// inherits it — differing claims within one service are an
	// analysis error (tako/mixed-footprint).
	Footprint *Footprint `json:"footprint,omitempty"`
	// Timezone is a Cron's WithTimezone claim (IANA name); empty = UTC.
	Timezone string `json:"timezone,omitempty"`
	// DeadlineSeconds is a Cron's WithDeadline claim; 0 = 180s.
	DeadlineSeconds int `json:"deadline_seconds,omitempty"`
	// Singleflight marks a Cron declared with CronConfig.Singleflight:
	// the handler runs under the §4.4 lease, collapsing overlapping
	// runs across instances.
	Singleflight bool `json:"singleflight,omitempty"`
	// Binding is the bound source's name for Worker/Subscribe/Job
	// handlers: the queue or topic name, or "<bucket>.Uploaded" for
	// bucket-event subscribers.
	Binding string `json:"binding,omitempty"`
	// RequiresAuth marks a route declared with Route.SignIn: the shim
	// guarantees ctx.User past a 401 gate. Route.Allow sets it too — a
	// policy takes a User, so a route with one is authenticated by
	// construction and "Allow implies SignIn" is a fact of the graph
	// rather than a sentence in a doc comment.
	RequiresAuth bool `json:"requires_auth,omitempty"`
	// PolicyRoles are the roles a RequireRole policy admits, for the
	// summary line; nil when the policy has a hand-written body.
	PolicyRoles []string `json:"policy_roles,omitempty"`
	// Policy is the declared tako.Policy var this route is behind
	// (Route.Allow), as generated code references it within the
	// handler's package — "Editors". Empty means the route is open to
	// anyone who signed in.
	//
	// It is here so that "which of my routes can a stranger reach" is a
	// question the graph answers. Before it, authorization lived in
	// handler bodies and no tool could see it.
	Policy string `json:"policy,omitempty"`
	// Private marks a route declared with Route.Private: IAM-only
	// ingress, unreachable by browsers (excluded from generated
	// browser clients; enforced at deploy from Phase H's service
	// slice).
	Private bool `json:"private,omitempty"`
	// MaxAge is Route.MaxAge in SECONDS: how long a shared cache may
	// keep this page's response. 0 is no-cache, which is every page
	// that does not ask otherwise.
	MaxAge int `json:"max_age,omitempty"`
	// Idempotent marks a mutation route declared with Route.Idempotent.
	Idempotent bool `json:"idempotent,omitempty"`
	// RateLimitRequests and RateLimitWindowSeconds carry Route.RateLimit.
	RateLimitRequests      int `json:"rate_limit_requests,omitempty"`
	RateLimitWindowSeconds int `json:"rate_limit_window_seconds,omitempty"`
	// Tool is the MCP tool description declared with Route.Tool on an API
	// endpoint; when non-empty, the generated service mounts POST /_tako/api/mcp
	// and exposes this endpoint as a Model Context Protocol tool.
	Tool string `json:"tool,omitempty"`
	// ToolSchema is the compile-time JSON Schema (serialized JSON object)
	// for the MCP tool's input parameters (combining path, query, and body
	// fields), populated when Tool is non-empty.
	ToolSchema string `json:"tool_schema,omitempty"`
	// BindingKind distinguishes a Subscribe handler's source: "topic" or
	// "bucket". Empty for workers (always a queue) and sync handlers.
	BindingKind string `json:"binding_kind,omitempty"`
	// ReqType names the request struct as generated code references it
	// within the handler's package; empty for struct{}.
	ReqType string `json:"req_type,omitempty"`
	// ReqRef and ResRef are the request/response types as OTHER
	// packages' generated code references them (package-name
	// qualified, e.g. "billing.ChargeReq") — remote call stubs (§2.12)
	// name both. ResRef may be a basic or slice expression.
	ReqRef string `json:"req_ref,omitempty"`
	ResRef string `json:"res_ref,omitempty"`
	// Bindings are the request struct's tagged fields, in source order.
	Bindings []Binding `json:"bindings,omitempty"`
	// HasBody reports whether untagged request fields bind from the JSON
	// body.
	HasBody bool `json:"has_body,omitempty"`
	// ResBlob reports whether the result type is tako.Blob, streamed
	// instead of JSON-encoded.
	ResBlob bool `json:"res_blob,omitempty"`
	// Pos is the declaration position as path:line:col.
	Pos string `json:"pos"`
}

// Binding is one tagged request-struct field: where it binds from and the
// static type the generated decode uses.
type Binding struct {
	// Field is the request struct field name.
	Field string `json:"field"`
	// Kind is "path", "query", "form", or "blob" (multipart file field).
	Kind string `json:"kind"`
	// Name is the parameter name bound from (tag value).
	Name string `json:"name"`
	// Type is the field's Go type: string, bool, int, int64, or float64.
	Type string `json:"type"`
}

// Edge records that a handler uses a resource or calls another service's
// endpoint; edges drive derived IAM.
type Edge struct {
	// From is the using handler's Var.
	From string `json:"from"`
	// To is the used Resource's Name, or the callee Handler's Var for call
	// edges.
	To string `json:"to"`
	// ToKind is the target Resource's Kind ("entity", "bucket", …).
	// Resource names are only unique per kind — gallery has both a
	// bucket and an entity named "photos" — and grant derivation needs
	// the pair. Empty for call edges.
	ToKind string `json:"to_kind,omitempty"`
	// Kind is "resource" or "call".
	Kind string `json:"kind"`
	// Verb is the access class: "read", "write", "publish", "sign",
	// "run", or "call".
	Verb string `json:"verb"`
}

// AlertCondition is one alert's condition, as the analyzer sees it.
type AlertCondition struct {
	// Op is "above", "below" or "absent".
	Op string `json:"op"`
	// SubjectKind names WHAT is watched: counter, histogram, queue,
	// subscriber, cron, job, singleton, service, route, site, platform.
	SubjectKind string `json:"subject_kind"`
	// SubjectName is the declared name (a counter's name, a queue's
	// name, a route pattern, a platform metric type).
	SubjectName string `json:"subject_name,omitempty"`
	// SubjectVar is the declaring var for subjects identified by
	// declaration rather than name (handlers, services).
	SubjectVar string `json:"subject_var,omitempty"`
	// Reading is how the subject is reduced: rate, count, sum, mean,
	// percentile — or a preset's own name for the derived ones.
	Reading string `json:"reading"`
	// Quantile is set when Reading is "percentile" or for SlowerThan.
	Quantile float64 `json:"quantile,omitempty"`
	// Threshold is the comparison value; unused for "absent".
	Threshold float64 `json:"threshold,omitempty"`
	// ForSeconds is how long the breach must persist — or, for
	// "absent", the LOOKBACK.
	ForSeconds int `json:"for_seconds,omitempty"`
	// EverySeconds is the reduction period; zero means derive it.
	EverySeconds int `json:"every_seconds,omitempty"`
	// Matchers are extra label matchers for a platform subject.
	Matchers []string `json:"matchers,omitempty"`
	// On selects which of a consumer's two queues a queue condition
	// watches: "live" or "dead". They are the same two gauges on two
	// subscriptions, so this is the only thing that differs.
	On string `json:"on,omitempty"`
	// ScopedTo is set when a Google metric is read about a tako object
	// ("service_metric", "queue_metric"): tako writes the resource
	// matcher from the subject rather than making the user spell a
	// physical, env-prefixed name it cannot know at declaration time.
	ScopedTo string `json:"scoped_to,omitempty"`
	// MetricType is Google's metric type for a scoped metric. (An
	// unscoped PlatformMetric keeps it in SubjectName, which is the
	// whole subject it has.)
	MetricType string `json:"metric_type,omitempty"`
	// Framework names one of tako's OWN metrics when the condition reads
	// it directly — "requests" or "request_ms" — as opposed to a metric
	// the user declared. The names are internal/metrics'.
	Framework string `json:"framework,omitempty"`
	// Status narrows a requests reading to one response class.
	Status string `json:"status,omitempty"`
	// Ctor is the SDK constructor this condition was written with —
	// "RequestsSlow", "WhenAbove". Recorded so `tako alerts` can say
	// which call produced a query, which is what makes a preset
	// forkable: you cannot rewrite by hand what you cannot identify.
	//
	// Derived here rather than reconstructed from Reading downstream. A
	// second reading→constructor table would be a copy free to drift
	// from this one, which is the failure FA1 was about.
	Ctor string `json:"ctor,omitempty"`
}
