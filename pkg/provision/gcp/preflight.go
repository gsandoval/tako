package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// preflightAPIs are the services every deploy touches.
//
// cloudresourcemanager is in here for a reason worth stating: a BRAND
// NEW project does not have it, and without it nothing can read or
// write an IAM policy — so every derived runtime grant fails, and so
// does the ProjectNumber lookup the deploy needs for deterministic Run
// URLs. It was missing until a fresh project was tried (SC2, 2026-08-10)
// and `tako setup` — the command whose whole job is preparing a project
// — could not prepare one.
var preflightAPIs = []string{
	runHost,
	iamHost,
	artifactHost,
	storageHost,
	crmHost,
}

// Perm is a required permission and the narrowest role that grants it.
// Remediation names that role, never a broader one — and `tako setup`
// grants exactly these, which is why the two must come from one table.
type Perm struct{ Name, Role string }

// preflightPerms maps required permissions to the narrowest role that
// grants them — the remediation text names that role, never broader.
var preflightPerms = []Perm{
	{"run.services.create", "roles/run.admin"},
	{"run.services.update", "roles/run.admin"},
	{"run.services.setIamPolicy", "roles/run.admin"},
	{"iam.serviceAccounts.create", "roles/iam.serviceAccountAdmin"},
	{"iam.serviceAccounts.actAs", "roles/iam.serviceAccountUser"},
	{"artifactregistry.repositories.create", "roles/artifactregistry.admin"},
	{"storage.buckets.create", "roles/storage.admin"},
	// Derived runtime grants are policy writes on the project and its
	// resources — every app has at least its services' policies.
	{"resourcemanager.projects.setIamPolicy", "roles/resourcemanager.projectIamAdmin"},
	{"iam.serviceAccounts.setIamPolicy", "roles/iam.serviceAccountAdmin"},
}

// Needs are the backend surfaces this app's graph actually uses; the
// preflight only probes what the deploy will touch.
type Needs struct {
	Datastore bool // any entity declared
	PubSub    bool // any queue, topic, or async handler declared
	Scheduler bool // any cron declared (Cloud Scheduler triggers, T2)
	Tasks     bool // any rate-limited or delay-published queue (Cloud Tasks, T3)
	// Secrets are the declared secrets' PHYSICAL (env-prefixed) names.
	// tako never creates secrets (values are data the user owns):
	// preflight verifies each exists and prints the exact create
	// command when one does not.
	Secrets []string
	// Metrics is set when the app declares any counter or histogram:
	// the runtime writes them to Cloud Monitoring, which must be on.
	Metrics bool
	// SignBlob is set when any handler mints signed URLs (sign edges):
	// the runtime calls the IAM Credentials API, which must be enabled.
	SignBlob bool
	// Domains are the custom domains the app declares (WithDomain).
	// Cloud Run domain mappings exist in a subset of regions, and a
	// domain must be verified as YOURS once per project before it can be
	// mapped — both are gaps preflight names before anything is built.
	Domains []string
	// AuthProviders are the sign-in providers the app declares
	// (tako.Auth options): preflight verifies Identity Platform is
	// initialized and each declared provider configured, printing the
	// exact console steps when not — tako never mutates auth config
	// (the OAuth consent screen is genuinely interactive).
	AuthProviders []string
	// EntityTTL is set when any entity declares an entity:"ttl" field,
	// which requires datastore.indexes.update to enable native Firestore
	// in Datastore mode TTL policies.
	EntityTTL bool
	// DNSProject is set when --dns-project or TAKO_DNS_PROJECT asks
	// tako to reconcile custom-domain records in Cloud DNS.
	DNSProject string
	// VertexAI is set when the app declares any tako.AI resource:
	// the runtime calls Vertex AI publisher models via aiplatform.googleapis.com.
	VertexAI bool
}

// Requirements is what THIS graph needs on a project: the APIs to
// enable and the permissions to hold, with the role granting each.
//
// One table, two readers. Preflight reports what is missing and `tako
// setup` grants it — if those derived their own lists, setup would one
// day grant a set that preflight still called incomplete, and the user
// would be told to run the command they had just run.
func Requirements(needs Needs) ([]string, []Perm) {
	apis := append([]string{}, preflightAPIs...)
	perms := append([]Perm{}, preflightPerms...)
	if needs.Datastore {
		apis = append(apis, datastoreHost, firestoreHost)
		perms = append(perms, Perm{"datastore.indexes.create", "roles/datastore.indexAdmin"})
	}
	if needs.EntityTTL {
		perms = append(perms, Perm{"datastore.indexes.update", "roles/datastore.indexAdmin"})
	}
	if needs.DNSProject != "" {
		apis = append(apis, dnsHost)
		perms = append(perms, Perm{"dns.changes.create", "roles/dns.admin"})
	}
	if needs.Scheduler {
		apis = append(apis, schedulerHost)
		perms = append(perms, Perm{"cloudscheduler.jobs.create", "roles/cloudscheduler.admin"})
	}
	if needs.Tasks {
		apis = append(apis, tasksHost)
		perms = append(perms, Perm{"cloudtasks.queues.create", "roles/cloudtasks.admin"})
	}
	if needs.PubSub {
		apis = append(apis, pubsubHost)
		perms = append(perms,
			Perm{"pubsub.topics.create", "roles/pubsub.admin"},
			Perm{"pubsub.subscriptions.create", "roles/pubsub.admin"})
	}
	if len(needs.Secrets) > 0 {
		apis = append(apis, secretHost)
		perms = append(perms,
			Perm{"secretmanager.secrets.get", "roles/secretmanager.viewer"},
			Perm{"secretmanager.secrets.setIamPolicy", "roles/secretmanager.admin"})
	}
	if needs.Metrics {
		apis = append(apis, monitoringHost)
	}
	if needs.SignBlob {
		apis = append(apis, iamCredsHost)
	}
	if len(needs.AuthProviders) > 0 {
		apis = append(apis, identityHost)
		if slices.Contains(needs.AuthProviders, "google") {
			apis = append(apis, firebaseHost)
		}
	}
	if needs.VertexAI {
		apis = append(apis, aiplatformHost)
	}
	return apis, perms
}

// Preflight checks credentials, APIs, and permissions before any
// mutation — every gap is one line with its fix (preflight-as-UX).
// It returns the API short names it verified, for the CLI's ok line.
func (c *Client) Preflight(ctx context.Context, needs Needs) ([]string, error) {
	var gaps []string

	apis, perms := Requirements(needs)

	for _, api := range apis {
		var state struct {
			State string `json:"state"`
		}
		url := c.url(serviceuseHost, "/v1/projects/%s/services/%s", c.Project, api)
		if err := c.do(ctx, http.MethodGet, url, nil, &state); err != nil {
			// Classify handles bad project / no auth; a serviceusage 403
			// means we cannot even ask — report and stop.
			return nil, Classify(err, c.Project, "check enabled APIs", "roles/serviceusage.serviceUsageViewer")
		}
		if state.State != "ENABLED" {
			gaps = append(gaps, fmt.Sprintf("the %s API is disabled — enable it with the rest: tako setup --project %s", api, c.Project))
		}
	}

	var granted struct {
		Permissions []string `json:"permissions"`
	}
	ask := make([]string, len(perms))
	for i, p := range perms {
		ask[i] = p.Name
	}
	url := c.url(crmHost, "/v1/projects/%s:testIamPermissions", c.Project)
	if err := c.do(ctx, http.MethodPost, url, map[string]any{"permissions": ask}, &granted); err != nil {
		return nil, Classify(err, c.Project, "check permissions", "roles/viewer")
	}
	have := map[string]bool{}
	for _, p := range granted.Permissions {
		have[p] = true
	}
	for _, p := range perms {
		if !have[p.Name] {
			gaps = append(gaps, fmt.Sprintf("you lack %s — grant it with the rest: tako setup --project %s", p.Name, c.Project))
		}
	}

	// Declared secrets must exist before their services boot (boot
	// refuses to serve with one unset — the same contract as local's
	// .env). Missing is a distinct, fixable state with its own command.
	for _, physical := range needs.Secrets {
		u := c.url(secretHost, "/v1/projects/"+c.Project+"/secrets/"+physical)
		err := c.do(ctx, http.MethodGet, u, nil, nil)
		if ae, ok := err.(*apiError); ok && ae.Status == http.StatusNotFound {
			gaps = append(gaps, fmt.Sprintf("secret %s does not exist in %s — create it: printf '<value>' | gcloud secrets create %s --data-file=- --project %s", physical, c.Project, physical, c.Project))
		}
	}

	// APIs and roles can be right while the Datastore database simply
	// doesn't exist — a distinct, fixable state with its own command.
	if needs.Datastore {
		probe := map[string]any{"keys": []any{map[string]any{
			"path": []map[string]any{{"kind": "tako-preflight", "name": "probe"}},
		}}}
		err := c.do(ctx, http.MethodPost, c.url(datastoreHost, "/v1/projects/"+c.Project+":lookup"), probe, nil)
		if ae, ok := err.(*apiError); ok && (ae.Status == http.StatusNotFound || strings.Contains(ae.Message, "database")) {
			gaps = append(gaps, fmt.Sprintf("no Datastore database in %s — create it: tako datastore create --region <region> --project %s\n    (the location is permanent, so tako will not pick one for you)", c.Project, c.Project))
		}
	}

	// Custom domains: the region must support mappings at all, and each
	// domain must already be verified as yours. Both fail late and
	// obscurely at the API otherwise — after images are built and
	// services are live — so they are named here, before anything runs.
	if len(needs.Domains) > 0 {
		if !RegionMaps(c.Region) {
			gaps = append(gaps, fmt.Sprintf("Cloud Run domain mappings are not available in %s — deploy to one of %s (tako deploy --region <region>), or drop the Domain field and use the run.app URL",
				c.Region, strings.Join(MappableRegions, ", ")))
		}
		// Ownership is proven once per project, in Search Console. If the
		// listing itself fails we do NOT gate on it: the authoritative
		// check is at create time, and that error names the same fix.
		if verified, err := c.verifiedDomains(ctx); err == nil {
			seenUnverified := map[string]bool{}
			for _, d := range needs.Domains {
				if verifiedFor(verified, d) {
					continue
				}
				base := verifiableBase(d)
				if seenUnverified[base] {
					continue
				}
				seenUnverified[base] = true
				gaps = append(gaps, fmt.Sprintf("%s is not verified for %s — prove you own it once: gcloud domains verify %s (this opens Search Console), then re-run tako deploy",
					base, c.Project, base))
			}
		}
	}

	for _, p := range needs.AuthProviders {
		if p == "google" {
			if ok, msg := c.GoogleProviderReady(ctx); !ok {
				gaps = append(gaps, msg)
			}
		}
	}

	if len(gaps) > 0 {
		return nil, fmt.Errorf("preflight found %d gap(s):\n  %s", len(gaps), strings.Join(gaps, "\n  "))
	}
	short := make([]string, len(apis))
	for i, api := range apis {
		short[i] = strings.TrimSuffix(api, ".googleapis.com")
	}
	return short, nil
}

// ProjectNumber resolves the project's numeric id — deterministic Run
// URLs and the Pub/Sub service agent's email are derived from it.
func (c *Client) ProjectNumber(ctx context.Context) (string, error) {
	var out struct {
		ProjectNumber string `json:"projectNumber"`
	}
	url := c.url(crmHost, "/v1/projects/"+c.Project)
	if err := c.do(ctx, http.MethodGet, url, nil, &out); err != nil {
		return "", Classify(err, c.Project, "resolve the project number", "roles/viewer")
	}
	return out.ProjectNumber, nil
}

// doIdentity runs one Identity Platform admin call. These endpoints
// demand a quota project on user ADC credentials (the
// x-goog-user-project header) — the recorded W5 gotcha.
func (c *Client) doIdentity(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-goog-user-project", c.Project)
	res, err := c.HC.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode/100 != 2 {
		return parseAPIError(res.StatusCode, url, raw)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// isNotFoundOrDenied matches the "Identity Platform not set up yet"
// answers (the API 404s or 403s CONFIGURATION_NOT_FOUND before
// initialization).
func isNotFoundOrDenied(err error) bool {
	ae, ok := err.(*apiError)
	return ok && (ae.Status == http.StatusNotFound || ae.Status == http.StatusForbidden)
}

// AuthClient is Identity Platform's browser client configuration plus
// the domain registrations sign-in popups require.
type AuthClient struct {
	APIKey     string
	AuthDomain string
}

// googleProviderSteps: the ONE genuinely manual step of the whole
// auth feature. Google's OAuth clients for external apps have no
// public creation API — but the Firebase console auto-provisions one
// behind a single toggle, so that is the primary instruction (the
// hand-built GCP path stays as the fallback for org-restricted
// consoles).
func googleProviderSteps(project string) string {
	return fmt.Sprintf("enable the Google provider (the one manual step): https://console.firebase.google.com/project/%s/authentication/providers → Google → Enable (pick a support email) → Save — the Firebase console auto-provisions the OAuth client. Manual alternative: APIs & Services → OAuth consent screen, then Credentials → OAuth client ID (Web application, redirect URI https://%s.firebaseapp.com/__/auth/handler), pasted into Identity Platform → Providers → Google", project, project)
}

// GoogleProviderReady reports whether the Google sign-in provider in
// Identity Platform is enabled with a real OAuth web client ID.
func (c *Client) GoogleProviderReady(ctx context.Context) (bool, string) {
	base := c.url(identityHost, "/admin/v2/projects/"+c.Project)
	var idps struct {
		Configs []struct {
			Name     string `json:"name"`
			Enabled  bool   `json:"enabled"`
			ClientID string `json:"clientId"`
		} `json:"defaultSupportedIdpConfigs"`
	}
	if err := c.doIdentity(ctx, http.MethodGet, base+"/defaultSupportedIdpConfigs", nil, &idps); err != nil {
		return false, fmt.Sprintf("the Google sign-in provider is not configured in %s — %s", c.Project, googleProviderSteps(c.Project))
	}
	enabled, clientID := false, ""
	for _, cfg := range idps.Configs {
		if strings.HasSuffix(cfg.Name, "google.com") && cfg.Enabled {
			enabled, clientID = true, cfg.ClientID
		}
	}
	switch {
	case !enabled:
		return false, fmt.Sprintf("the Google sign-in provider is not configured in %s — %s", c.Project, googleProviderSteps(c.Project))
	case !strings.HasSuffix(clientID, ".apps.googleusercontent.com"):
		return false, fmt.Sprintf("the Google provider in %s has client id %q, which is not a real OAuth web client — sign-in will fail with invalid_client; %s", c.Project, clientID, googleProviderSteps(c.Project))
	default:
		return true, ""
	}
}

// EnsureAuthClient makes the app's declared sign-in REAL, automating
// every mechanical piece and stopping only at the one trust/console
// step tako cannot do: it initializes Identity Platform when absent,
// enables the email provider when declared (the declaration IS the
// decision), verifies a declared Google provider carries a real OAuth
// client (the console accepts placeholders; Google then answers
// invalid_client at the first popup), reads the browser client config,
// and registers the given service hosts as authorized sign-in domains.
// mutate=false (tako deploy --plan) checks and narrates without
// touching anything.
func (c *Client) EnsureAuthClient(ctx context.Context, hosts, providers []string, mutate bool, say func(format string, args ...any)) (AuthClient, error) {
	base := c.url(identityHost, "/admin/v2/projects/"+c.Project)
	var config struct {
		SignIn struct {
			Email struct {
				Enabled bool `json:"enabled"`
			} `json:"email"`
		} `json:"signIn"`
		Client struct {
			APIKey            string `json:"apiKey"`
			FirebaseSubdomain string `json:"firebaseSubdomain"`
		} `json:"client"`
		AuthorizedDomains []string `json:"authorizedDomains"`
	}
	err := c.doIdentity(ctx, http.MethodGet, base+"/config", nil, &config)
	if isNotFoundOrDenied(err) {
		// Uninitialized: mechanical, automated.
		if !mutate {
			say("auth         would initialize Identity Platform (mechanical, done on a real deploy)")
			return AuthClient{}, nil
		}
		// initializeAuth lives on the /v2/ surface; only the config
		// resource is under /admin/v2/ (a wrong path gets Google's HTML
		// 404 page, not a JSON error).
		if err := c.doIdentity(ctx, http.MethodPost, c.url(identityHost, "/v2/projects/"+c.Project+"/identityPlatform:initializeAuth"), map[string]any{}, nil); err != nil {
			return AuthClient{}, fmt.Errorf("initializing Identity Platform: %w", err)
		}
		say("auth         initialized Identity Platform")
		if err := c.doIdentity(ctx, http.MethodGet, base+"/config", nil, &config); err != nil {
			return AuthClient{}, fmt.Errorf("reading the Identity Platform config after initialization: %w", err)
		}
	} else if err != nil {
		return AuthClient{}, fmt.Errorf("reading the Identity Platform client config: %w", err)
	}

	for _, p := range providers {
		switch p {
		case "email":
			if !config.SignIn.Email.Enabled {
				// Declared → enabled: the declaration is the decision.
				if !mutate {
					say("auth         would enable the email/password provider (declared)")
					continue
				}
				body := map[string]any{"signIn": map[string]any{"email": map[string]any{"enabled": true, "passwordRequired": true}}}
				if err := c.doIdentity(ctx, http.MethodPatch, base+"/config?updateMask=signIn.email", body, nil); err != nil {
					return AuthClient{}, fmt.Errorf("enabling the email provider: %w", err)
				}
				say("auth         email/password provider enabled (declared)")
			}
		case "google":
			var idps struct {
				Configs []struct {
					Name     string `json:"name"`
					Enabled  bool   `json:"enabled"`
					ClientID string `json:"clientId"`
				} `json:"defaultSupportedIdpConfigs"`
			}
			if err := c.doIdentity(ctx, http.MethodGet, base+"/defaultSupportedIdpConfigs", nil, &idps); err != nil {
				return AuthClient{}, fmt.Errorf("checking sign-in providers: %w", err)
			}
			enabled, clientID := false, ""
			for _, cfg := range idps.Configs {
				if strings.HasSuffix(cfg.Name, "google.com") && cfg.Enabled {
					enabled, clientID = true, cfg.ClientID
				}
			}
			switch {
			case !enabled:
				return AuthClient{}, fmt.Errorf("the Google sign-in provider is not configured in %s — %s", c.Project, googleProviderSteps(c.Project))
			case !strings.HasSuffix(clientID, ".apps.googleusercontent.com"):
				return AuthClient{}, fmt.Errorf("the Google provider in %s has client id %q, which is not a real OAuth web client — sign-in will fail with invalid_client; %s", c.Project, clientID, googleProviderSteps(c.Project))
			}
		}
	}

	if config.Client.APIKey == "" {
		return AuthClient{}, fmt.Errorf("Identity Platform has no browser API key in %s — initialization normally provisions one (console → Identity Platform → Application setup details)", c.Project)
	}
	have := map[string]bool{}
	var current []string
	for _, d := range config.AuthorizedDomains {
		if !have[d] { // dedupe defensively — a raw PATCH can double up
			have[d] = true
			current = append(current, d)
		}
	}
	missing := []string{}
	for _, h := range hosts {
		if !have[h] {
			have[h] = true
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 || len(current) != len(config.AuthorizedDomains) {
		if !mutate {
			for _, d := range missing {
				say("auth         would authorize %s for sign-in", d)
			}
		} else {
			domains := append(current, missing...)
			body := map[string]any{"authorizedDomains": domains}
			if err := c.doIdentity(ctx, http.MethodPatch, base+"/config?updateMask=authorizedDomains", body, nil); err != nil {
				return AuthClient{}, fmt.Errorf("authorizing sign-in domains: %w", err)
			}
			for _, d := range missing {
				say("auth         %s authorized for sign-in", d)
			}
		}
	}

	sub := config.Client.FirebaseSubdomain
	if sub == "" {
		sub = c.Project
	}
	if mutate && slices.Contains(providers, "google") {
		allDomains := append([]string{}, current...)
		allDomains = append(allDomains, missing...)
		c.ensureFirebaseGoogleRedirectURIs(ctx, allDomains, sub+".firebaseapp.com", say)
	}
	return AuthClient{APIKey: config.Client.APIKey, AuthDomain: sub + ".firebaseapp.com"}, nil
}

// firebasePollInterval paces LRO polling in ensureFirebaseGoogleRedirectURIs;
// tests override it to keep fake-server polling instantaneous.
var firebasePollInterval = time.Second

// ensureFirebaseGoogleRedirectURIs registers https://<host>/__/auth/handler
// on the project's Google OAuth 2.0 Web Client via the Firebase Management
// API (firebase:provisionFirebaseApp) so same-origin /__/auth/handler
// reverse-proxying works on custom domains and Cloud Run URLs without
// triggering redirect_uri_mismatch ("This app's request is invalid").
func (c *Client) ensureFirebaseGoogleRedirectURIs(ctx context.Context, domains []string, defaultAuthDomain string, say func(format string, args ...any)) {
	var appsResp struct {
		Apps []struct {
			AppID       string `json:"appId"`
			DisplayName string `json:"displayName"`
		} `json:"apps"`
	}
	_ = c.doIdentity(ctx, http.MethodGet, c.url(firebaseHost, "/v1beta1/projects/%s/webApps", c.Project), nil, &appsResp)
	appID := ""
	for _, a := range appsResp.Apps {
		if a.DisplayName == "Default Web App" {
			appID = a.AppID
			break
		}
	}
	if appID == "" && len(appsResp.Apps) > 0 {
		appID = appsResp.Apps[0].AppID
	}
	if appID == "" {
		var createOp struct {
			Name string `json:"name"`
		}
		if err := c.doIdentity(ctx, http.MethodPost, c.url(firebaseHost, "/v1beta1/projects/%s/webApps", c.Project), map[string]any{"displayName": "Default Web App"}, &createOp); err == nil && createOp.Name != "" {
			for range 15 {
				time.Sleep(firebasePollInterval)
				var op struct {
					Done     bool `json:"done"`
					Response struct {
						AppID string `json:"appId"`
					} `json:"response"`
				}
				if err := c.doIdentity(ctx, http.MethodGet, c.url(firebaseHost, "/v1beta1/%s", createOp.Name), nil, &op); err == nil && op.Done {
					appID = op.Response.AppID
					break
				}
			}
		}
	}
	if appID == "" {
		return
	}
	seenURI := map[string]bool{}
	var redirectURIs []string
	addURI := func(host string) {
		host = strings.TrimSpace(host)
		if host == "" || host == "localhost" || strings.HasPrefix(host, "127.") {
			return
		}
		u := "https://" + host + "/__/auth/handler"
		if !seenURI[u] {
			seenURI[u] = true
			redirectURIs = append(redirectURIs, u)
		}
	}
	addURI(defaultAuthDomain)
	for _, d := range domains {
		addURI(d)
	}
	if len(redirectURIs) == 0 {
		return
	}
	payload := map[string]any{
		"appNamespace": appID,
		"parent":       "projects/" + c.Project,
		"webInput":     map[string]any{},
		"firebaseAuthInput": map[string]any{
			"googleSigninProviderMode": "PROVIDER_ENABLED",
			"googleSigninProviderConfig": map[string]any{
				"oauthRedirectUris": redirectURIs,
			},
		},
	}
	var provOp struct {
		Name string `json:"name"`
	}
	if err := c.doIdentity(ctx, http.MethodPost, c.url(firebaseHost, "/v1alpha/firebase:provisionFirebaseApp"), payload, &provOp); err == nil && provOp.Name != "" {
		for range 20 {
			time.Sleep(firebasePollInterval)
			var op struct {
				Done bool `json:"done"`
			}
			if err := c.doIdentity(ctx, http.MethodGet, c.url(firebaseHost, "/v1beta1/%s", provOp.Name), nil, &op); err == nil && op.Done {
				break
			}
		}
	}
}

// RemoveAuthorizedDomains unregisters hosts from sign-in — destroy's
// counterpart to the deploy's registration. Only ever called with
// tako-derived hosts; foreign domains are never touched.
func (c *Client) RemoveAuthorizedDomains(ctx context.Context, hosts []string, say func(format string, args ...any)) error {
	base := c.url(identityHost, "/admin/v2/projects/"+c.Project)
	var config struct {
		AuthorizedDomains []string `json:"authorizedDomains"`
	}
	if err := c.doIdentity(ctx, http.MethodGet, base+"/config", nil, &config); err != nil {
		if isNotFoundOrDenied(err) {
			return nil // no auth config: nothing registered
		}
		return err
	}
	drop := map[string]bool{}
	for _, h := range hosts {
		drop[h] = true
	}
	var keep []string
	removed := []string{}
	for _, d := range config.AuthorizedDomains {
		if drop[d] {
			removed = append(removed, d)
			continue
		}
		keep = append(keep, d)
	}
	if len(removed) == 0 {
		return nil
	}
	body := map[string]any{"authorizedDomains": keep}
	if err := c.doIdentity(ctx, http.MethodPatch, base+"/config?updateMask=authorizedDomains", body, nil); err != nil {
		return err
	}
	for _, d := range removed {
		if say != nil {
			say("✗ sign-in domain %s", d)
		}
	}
	return nil
}
