package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gsandoval/tako/internal/routes"
	"github.com/gsandoval/tako/pkg/backends"
)

const (
	oauthClientKind  = "_tako_oauth_client"
	oauthCodeKind    = "_tako_oauth_code"
	oauthTokenKind   = "_tako_oauth_token"
	oauthRefreshKind = "_tako_oauth_refresh"
	oauthCSRFCookie  = "_tako_oauth_csrf"

	oauthCodeTTL    = 10 * time.Minute
	oauthTokenTTL   = time.Hour
	oauthRefreshTTL = 30 * 24 * time.Hour
)

var (
	oauthEnabled atomic.Bool
	oauthIndexed = []string{sessionUIDField}
)

type oauthClientRecord struct {
	ClientID     string    `json:"client_id"`
	ClientName   string    `json:"client_name"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at"`
}

type oauthCodeRecord struct {
	ID                  string    `json:"id"`
	ClientID            string    `json:"client_id"`
	RedirectURI         string    `json:"redirect_uri"`
	UID                 string    `json:"uid"`
	Email               string    `json:"email"`
	Name                string    `json:"name"`
	Roles               []string  `json:"roles,omitempty"`
	Provider            string    `json:"provider,omitempty"`
	EmailVerified       bool      `json:"emailVerified,omitempty"`
	Scope               string    `json:"scope,omitempty"`
	CodeChallenge       string    `json:"code_challenge"`
	CodeChallengeMethod string    `json:"code_challenge_method"`
	FamilyID            string    `json:"family_id"`
	Used                bool      `json:"used,omitempty"`
	ExpiresAt           time.Time `json:"expires_at"`
}

type oauthTokenRecord struct {
	ID            string    `json:"id"`
	UID           string    `json:"uid"`
	Email         string    `json:"email"`
	Name          string    `json:"name"`
	Roles         []string  `json:"roles,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	EmailVerified bool      `json:"emailVerified,omitempty"`
	Scope         string    `json:"scope,omitempty"`
	ClientID      string    `json:"client_id"`
	FamilyID      string    `json:"family_id"`
	Stale         bool      `json:"stale,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type oauthRefreshRecord struct {
	ID            string    `json:"id"`
	UID           string    `json:"uid"`
	Email         string    `json:"email"`
	Name          string    `json:"name"`
	Roles         []string  `json:"roles,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	EmailVerified bool      `json:"emailVerified,omitempty"`
	Scope         string    `json:"scope,omitempty"`
	ClientID      string    `json:"client_id"`
	FamilyID      string    `json:"family_id"`
	Used          bool      `json:"used,omitempty"`
	Revoked       bool      `json:"revoked,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// MountOAuth registers Tako's built-in OAuth 2.1 + PKCE Authorization Server
// endpoints and RFC 9728 / RFC 8414 discovery metadata on mux.
func MountOAuth(mux *http.ServeMux, _ ...string) {
	oauthEnabled.Store(true)
	mux.Handle(routes.PatternWellKnownProtectedResource, handleProtectedResource())
	mux.Handle(routes.PatternWellKnownAuthServer, handleAuthServer())
	mux.Handle(routes.PatternOAuthRegister, handleOAuthRegister())
	mux.Handle(routes.PatternOAuthAuthorize, handleOAuthAuthorize())
	mux.Handle(routes.PatternOAuthToken, handleOAuthToken())
	mux.Handle(routes.PatternOAuthRevoke, handleOAuthRevoke())
}

func oauthOrigin(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "localhost"
	}
	scheme := "https"
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); strings.EqualFold(proto, "http") {
		scheme = "http"
	} else if !strings.EqualFold(proto, "https") && isLoopbackHost(host) {
		scheme = "http"
	}
	return scheme + "://" + host
}

func isLoopbackHost(hostPort string) bool {
	h := hostPort
	if host, _, err := net.SplitHostPort(hostPort); err == nil {
		h = host
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || strings.HasSuffix(h, ".localhost")
}

func wwwAuthenticateHeader(r *http.Request) string {
	return fmt.Sprintf("Bearer resource_metadata=%q", oauthOrigin(r)+routes.WellKnownProtectedResource)
}

func handleProtectedResource() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := oauthOrigin(r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 origin,
			"authorization_servers":    []string{origin},
			"bearer_methods_supported": []string{"header"},
			"scopes_supported":         []string{"openid", "profile", "email", "mcp", "admin"},
		})
	})
}

func handleAuthServer() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := oauthOrigin(r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                origin,
			"authorization_endpoint":                origin + routes.OAuthAuthorize,
			"token_endpoint":                        origin + routes.OAuthToken,
			"registration_endpoint":                 origin + routes.OAuthRegister,
			"revocation_endpoint":                   origin + routes.OAuthRevoke,
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"code_challenge_methods_supported":      []string{"S256"},
			"scopes_supported":                      []string{"openid", "profile", "email", "mcp", "admin"},
		})
	})
}

func handleOAuthRegister() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientName   string   `json:"client_name"`
			RedirectURIs []string `json:"redirect_uris"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON request body")
			return
		}
		if len(body.RedirectURIs) == 0 {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must include at least one URI")
			return
		}
		for _, uri := range body.RedirectURIs {
			if _, _, errMsg := validateOAuthRedirectURI(uri); errMsg != "" {
				writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", errMsg)
				return
			}
		}
		store := entityStore(r.Context())
		if store == nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "entity store is not wired")
			return
		}
		clientName := strings.TrimSpace(body.ClientName)
		if clientName == "" {
			clientName = "OAuth Client"
		}
		clientID := "tako_" + randomHex(16)
		rec := oauthClientRecord{
			ClientID:     clientID,
			ClientName:   clientName,
			RedirectURIs: append([]string(nil), body.RedirectURIs...),
			CreatedAt:    time.Now().UTC(),
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "marshaling client")
			return
		}
		if err := store.Put(r.Context(), oauthClientKind, clientID, raw, nil); err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "saving client")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"client_id":                  rec.ClientID,
			"client_name":                rec.ClientName,
			"redirect_uris":              rec.RedirectURIs,
			"token_endpoint_auth_method": "none",
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
		})
	})
}

func handleOAuthAuthorize() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodPost:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		store := entityStore(r.Context())
		if store == nil {
			http.Error(w, "entity store is not wired", http.StatusInternalServerError)
			return
		}

		var clientID, redirectURI, responseType, scope, state, codeChallenge, codeChallengeMethod string
		if r.Method == http.MethodGet {
			q := r.URL.Query()
			clientID = strings.TrimSpace(q.Get("client_id"))
			redirectURI = strings.TrimSpace(q.Get("redirect_uri"))
			responseType = strings.TrimSpace(q.Get("response_type"))
			scope = strings.TrimSpace(q.Get("scope"))
			state = q.Get("state")
			codeChallenge = strings.TrimSpace(q.Get("code_challenge"))
			codeChallengeMethod = strings.TrimSpace(q.Get("code_challenge_method"))
		} else {
			if err := r.ParseForm(); err != nil {
				http.Error(w, "invalid form body", http.StatusBadRequest)
				return
			}
			clientID = strings.TrimSpace(r.FormValue("client_id"))
			redirectURI = strings.TrimSpace(r.FormValue("redirect_uri"))
			responseType = strings.TrimSpace(r.FormValue("response_type"))
			scope = strings.TrimSpace(r.FormValue("scope"))
			state = r.FormValue("state")
			codeChallenge = strings.TrimSpace(r.FormValue("code_challenge"))
			codeChallengeMethod = strings.TrimSpace(r.FormValue("code_challenge_method"))
		}

		clientRaw, err := store.Get(r.Context(), oauthClientKind, clientID)
		if err != nil {
			http.Error(w, "unknown client_id", http.StatusBadRequest)
			return
		}
		var client oauthClientRecord
		if json.Unmarshal(clientRaw, &client) != nil {
			http.Error(w, "invalid client record", http.StatusBadRequest)
			return
		}
		matchedRedirect := false
		for _, allowed := range client.RedirectURIs {
			if redirectURIMatches(allowed, redirectURI) {
				matchedRedirect = true
				break
			}
		}
		if !matchedRedirect {
			http.Error(w, "redirect_uri is not registered for client_id", http.StatusBadRequest)
			return
		}
		if responseType != "code" {
			redirectOAuthError(w, r, redirectURI, state, "unsupported_response_type", "only response_type=code is supported")
			return
		}
		if codeChallenge == "" || codeChallengeMethod != "S256" {
			redirectOAuthError(w, r, redirectURI, state, "invalid_request", "PKCE with code_challenge_method=S256 is required")
			return
		}

		session := loadSession(r)
		if session == nil {
			if r.Method == http.MethodPost {
				http.Error(w, authRequired, http.StatusUnauthorized)
				return
			}
			signinURL := routes.SignIn + "?next=" + url.QueryEscape(r.URL.RequestURI())
			http.Redirect(w, r, signinURL, http.StatusFound)
			return
		}

		if r.Method == http.MethodGet {
			csrf := randomHex(24)
			http.SetCookie(w, &http.Cookie{
				Name:     oauthCSRFCookie,
				Value:    csrf,
				Path:     routes.OAuthAuthorize,
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				Secure:   !isLocalBackend() && !isLoopbackHost(r.Host),
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'none'; style-src 'unsafe-inline'; object-src 'none'; base-uri 'none'")
			_, _ = fmt.Fprint(w, renderOAuthConsentHTML(client, session, redirectURI, responseType, scope, state, codeChallenge, codeChallengeMethod, csrf))
			return
		}

		// POST consent confirmation.
		csrfCookie, err := r.Cookie(oauthCSRFCookie)
		formCSRF := r.FormValue("csrf_token")
		if err != nil || csrfCookie.Value == "" || subtle.ConstantTimeCompare([]byte(csrfCookie.Value), []byte(formCSRF)) != 1 {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.FormValue("decision")), "deny") {
			redirectOAuthError(w, r, redirectURI, state, "access_denied", "user denied authorization")
			return
		}

		rawCode := randomBase64URL(32)
		codeHash := sha256Hex(rawCode)
		codeRec := oauthCodeRecord{
			ID:                  codeHash,
			ClientID:            client.ClientID,
			RedirectURI:         redirectURI,
			UID:                 session.UID,
			Email:               session.Email,
			Name:                session.Name,
			Roles:               append([]string(nil), session.Roles...),
			Provider:            session.Provider,
			EmailVerified:       session.EmailVerified,
			Scope:               scope,
			CodeChallenge:       codeChallenge,
			CodeChallengeMethod: codeChallengeMethod,
			FamilyID:            randomHex(16),
			ExpiresAt:           time.Now().UTC().Add(oauthCodeTTL),
		}
		doc, err := json.Marshal(codeRec)
		if err != nil {
			http.Error(w, "failed to encode authorization code", http.StatusInternalServerError)
			return
		}
		if err := store.Put(r.Context(), oauthCodeKind, codeHash, doc, nil); err != nil {
			http.Error(w, "failed to store authorization code", http.StatusInternalServerError)
			return
		}

		u, err := url.Parse(redirectURI)
		if err != nil {
			http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
			return
		}
		q := u.Query()
		q.Set("code", rawCode)
		if state != "" {
			q.Set("state", state)
		}
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})
}

func handleOAuthToken() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")

		params := parseOAuthTokenParams(r)
		store := entityStore(r.Context())
		if store == nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "entity store is not wired")
			return
		}

		switch strings.TrimSpace(params["grant_type"]) {
		case "authorization_code":
			handleAuthorizationCodeGrant(w, r, store, params)
		case "refresh_token":
			handleRefreshTokenGrant(w, r, store, params)
		default:
			writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token grants are supported")
		}
	})
}

func handleAuthorizationCodeGrant(w http.ResponseWriter, r *http.Request, store backends.Entity, params map[string]string) {
	code := strings.TrimSpace(params["code"])
	clientID := strings.TrimSpace(params["client_id"])
	redirectURI := strings.TrimSpace(params["redirect_uri"])
	verifier := strings.TrimSpace(params["code_verifier"])
	if code == "" || clientID == "" || redirectURI == "" || verifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, redirect_uri, and code_verifier are required")
		return
	}

	codeHash := sha256Hex(code)
	doc, err := store.Get(r.Context(), oauthCodeKind, codeHash)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or unknown authorization code")
		return
	}
	var rec oauthCodeRecord
	if json.Unmarshal(doc, &rec) != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "corrupt authorization code")
		return
	}
	if rec.Used {
		_ = revokeOAuthFamily(r.Context(), store, rec.UID, rec.FamilyID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code already used")
		return
	}
	if time.Now().UTC().After(rec.ExpiresAt) {
		_ = store.Delete(r.Context(), oauthCodeKind, codeHash)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code expired")
		return
	}
	if rec.ClientID != clientID || rec.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
		return
	}
	computed := pkceS256(verifier)
	if subtle.ConstantTimeCompare([]byte(computed), []byte(rec.CodeChallenge)) != 1 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier mismatch")
		return
	}

	rec.Used = true
	if updated, err := json.Marshal(rec); err == nil {
		_ = store.Put(r.Context(), oauthCodeKind, codeHash, updated, nil)
	}

	issueOAuthTokenPair(w, r, store, oauthTokenSubject{
		UID:           rec.UID,
		Email:         rec.Email,
		Name:          rec.Name,
		Roles:         rec.Roles,
		Provider:      rec.Provider,
		EmailVerified: rec.EmailVerified,
		Scope:         rec.Scope,
		ClientID:      rec.ClientID,
		FamilyID:      rec.FamilyID,
	})
}

func handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, store backends.Entity, params map[string]string) {
	rawRefresh := strings.TrimSpace(params["refresh_token"])
	clientID := strings.TrimSpace(params["client_id"])
	if rawRefresh == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	refreshHash := sha256Hex(rawRefresh)
	doc, err := store.Get(r.Context(), oauthRefreshKind, refreshHash)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or unknown refresh_token")
		return
	}
	var rec oauthRefreshRecord
	if json.Unmarshal(doc, &rec) != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "corrupt refresh_token")
		return
	}
	if rec.Used || rec.Revoked {
		// OAuth 2.1 replay protection: revoke the entire token family immediately.
		_ = revokeOAuthFamily(r.Context(), store, rec.UID, rec.FamilyID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token replay detected; session family revoked")
		return
	}
	if time.Now().UTC().After(rec.ExpiresAt) {
		_ = store.Delete(r.Context(), oauthRefreshKind, refreshHash)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token expired")
		return
	}
	if clientID != "" && rec.ClientID != clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}

	rec.Used = true
	if updated, err := json.Marshal(rec); err == nil {
		_ = store.Put(r.Context(), oauthRefreshKind, refreshHash, updated, oauthIndexed)
	}

	roles := rec.Roles
	if users := usersStore(r.Context()); users != nil {
		if account, err := users.Get(r.Context(), rec.UID); err == nil {
			if account.Disabled {
				_ = revokeOAuthFamily(r.Context(), store, rec.UID, rec.FamilyID)
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account is disabled")
				return
			}
			roles = account.Roles
		}
	}

	issueOAuthTokenPair(w, r, store, oauthTokenSubject{
		UID:           rec.UID,
		Email:         rec.Email,
		Name:          rec.Name,
		Roles:         roles,
		Provider:      rec.Provider,
		EmailVerified: rec.EmailVerified,
		Scope:         rec.Scope,
		ClientID:      rec.ClientID,
		FamilyID:      rec.FamilyID,
	})
}

type oauthTokenSubject struct {
	UID           string
	Email         string
	Name          string
	Roles         []string
	Provider      string
	EmailVerified bool
	Scope         string
	ClientID      string
	FamilyID      string
}

func issueOAuthTokenPair(w http.ResponseWriter, r *http.Request, store backends.Entity, sub oauthTokenSubject) {
	now := time.Now().UTC()
	rawAccess := "tk_at_" + randomBase64URL(32)
	accessHash := sha256Hex(rawAccess)
	accessRec := oauthTokenRecord{
		ID:            accessHash,
		UID:           sub.UID,
		Email:         sub.Email,
		Name:          sub.Name,
		Roles:         append([]string(nil), sub.Roles...),
		Provider:      sub.Provider,
		EmailVerified: sub.EmailVerified,
		Scope:         sub.Scope,
		ClientID:      sub.ClientID,
		FamilyID:      sub.FamilyID,
		ExpiresAt:     now.Add(oauthTokenTTL),
	}
	accessDoc, err := json.Marshal(accessRec)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "marshaling access token")
		return
	}
	if err := store.Put(r.Context(), oauthTokenKind, accessHash, accessDoc, oauthIndexed); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "storing access token")
		return
	}

	rawRefresh := "tk_rt_" + randomBase64URL(32)
	refreshHash := sha256Hex(rawRefresh)
	refreshRec := oauthRefreshRecord{
		ID:            refreshHash,
		UID:           sub.UID,
		Email:         sub.Email,
		Name:          sub.Name,
		Roles:         append([]string(nil), sub.Roles...),
		Provider:      sub.Provider,
		EmailVerified: sub.EmailVerified,
		Scope:         sub.Scope,
		ClientID:      sub.ClientID,
		FamilyID:      sub.FamilyID,
		ExpiresAt:     now.Add(oauthRefreshTTL),
	}
	refreshDoc, err := json.Marshal(refreshRec)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "marshaling refresh token")
		return
	}
	if err := store.Put(r.Context(), oauthRefreshKind, refreshHash, refreshDoc, oauthIndexed); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "storing refresh token")
		return
	}

	resp := map[string]any{
		"access_token":  rawAccess,
		"token_type":    "Bearer",
		"expires_in":    int(oauthTokenTTL.Seconds()),
		"refresh_token": rawRefresh,
	}
	if sub.Scope != "" {
		resp["scope"] = sub.Scope
	}
	writeJSON(w, http.StatusOK, resp)
}

func handleOAuthRevoke() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		params := parseOAuthTokenParams(r)
		rawToken := strings.TrimSpace(params["token"])
		if rawToken != "" {
			if store := entityStore(r.Context()); store != nil {
				h := sha256Hex(rawToken)
				_ = store.Delete(r.Context(), oauthTokenKind, h)
				if doc, err := store.Get(r.Context(), oauthRefreshKind, h); err == nil {
					var rec oauthRefreshRecord
					if json.Unmarshal(doc, &rec) == nil {
						rec.Revoked = true
						if updated, mErr := json.Marshal(rec); mErr == nil {
							_ = store.Put(r.Context(), oauthRefreshKind, h, updated, oauthIndexed)
						}
					}
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
	})
}

func loadOAuthAccessSession(ctx context.Context, store backends.Entity, rawBearer string) *sessionRecord {
	hash := sha256Hex(rawBearer)
	doc, err := store.Get(ctx, oauthTokenKind, hash)
	if err != nil {
		return nil
	}
	var rec oauthTokenRecord
	if json.Unmarshal(doc, &rec) != nil {
		return nil
	}
	if time.Now().UTC().After(rec.ExpiresAt) {
		_ = store.Delete(ctx, oauthTokenKind, hash)
		return nil
	}
	if rec.Stale {
		if users := usersStore(ctx); users != nil {
			if account, err := users.Get(ctx, rec.UID); err == nil {
				rec.Roles, rec.Stale = account.Roles, false
				if updated, mErr := json.Marshal(rec); mErr == nil {
					_ = store.Put(ctx, oauthTokenKind, hash, updated, oauthIndexed)
				}
			}
		}
	}
	return &sessionRecord{
		ID:            "oauth:" + hash,
		UID:           rec.UID,
		Email:         rec.Email,
		Name:          rec.Name,
		Roles:         rec.Roles,
		Provider:      rec.Provider,
		EmailVerified: rec.EmailVerified,
		Expires:       rec.ExpiresAt,
	}
}

func staleOAuthTokens(ctx context.Context, store backends.Entity, uid string) error {
	if store == nil {
		return nil
	}
	docs, err := store.Query(ctx, oauthTokenKind, backends.EntityQuery{
		Filters: []backends.Filter{{Field: sessionUIDField, Op: "=", Value: uid}},
	})
	if err != nil {
		return err
	}
	for _, doc := range docs {
		var rec oauthTokenRecord
		if json.Unmarshal(doc, &rec) != nil || rec.Stale {
			continue
		}
		rec.Stale = true
		if updated, err := json.Marshal(rec); err == nil {
			if err := store.Put(ctx, oauthTokenKind, rec.ID, updated, oauthIndexed); err != nil {
				return err
			}
		}
	}
	return nil
}

func revokeOAuthUser(ctx context.Context, store backends.Entity, uid string) error {
	if store == nil {
		return nil
	}
	for _, kind := range []string{oauthTokenKind, oauthRefreshKind} {
		docs, err := store.Query(ctx, kind, backends.EntityQuery{
			Filters: []backends.Filter{{Field: sessionUIDField, Op: "=", Value: uid}},
		})
		if err != nil {
			return err
		}
		for _, doc := range docs {
			var meta struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(doc, &meta) != nil || meta.ID == "" {
				continue
			}
			if err := store.Delete(ctx, kind, meta.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func revokeOAuthFamily(ctx context.Context, store backends.Entity, uid, familyID string) error {
	if store == nil || familyID == "" {
		return nil
	}
	for _, kind := range []string{oauthTokenKind, oauthRefreshKind} {
		docs, err := store.Query(ctx, kind, backends.EntityQuery{
			Filters: []backends.Filter{{Field: sessionUIDField, Op: "=", Value: uid}},
		})
		if err != nil {
			return err
		}
		for _, doc := range docs {
			var meta struct {
				ID       string `json:"id"`
				FamilyID string `json:"family_id"`
			}
			if json.Unmarshal(doc, &meta) != nil || meta.FamilyID != familyID {
				continue
			}
			_ = store.Delete(ctx, kind, meta.ID)
		}
	}
	return nil
}

func revokeBearerOAuthToken(ctx context.Context, r *http.Request) {
	bearer, ok := bearerTokenFromRequest(r)
	if !ok || bearer == "" {
		return
	}
	if store := entityStore(ctx); store != nil {
		_ = store.Delete(ctx, oauthTokenKind, sha256Hex(bearer))
	}
}

func bearerTokenFromRequest(r *http.Request) (string, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:]), true
	}
	return "", false
}

func validateOAuthRedirectURI(raw string) (*url.URL, bool, string) {
	if strings.Contains(raw, "#") {
		return nil, false, "redirect_uri must not contain a fragment (#)"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return nil, false, "redirect_uri must be a valid absolute URL"
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Hostname() == "" {
			return nil, false, "https redirect_uri must have a host"
		}
		return u, false, ""
	case "http":
		host := strings.ToLower(u.Hostname())
		if host != "127.0.0.1" && host != "::1" {
			return nil, false, "http redirect_uri is restricted to strict loopback 127.0.0.1 or [::1]"
		}
		portStr := u.Port()
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return nil, false, "loopback redirect_uri must specify an explicit port"
		}
		return u, true, ""
	default:
		return nil, false, "redirect_uri scheme must be https or loopback http"
	}
}

func redirectURIMatches(registered, requested string) bool {
	if registered == requested {
		return true
	}
	u1, lb1, err1 := validateOAuthRedirectURI(registered)
	u2, lb2, err2 := validateOAuthRedirectURI(requested)
	if err1 != "" || err2 != "" || !lb1 || !lb2 {
		return false
	}
	// RFC 8252 §7.3 allows ephemeral loopback ports to vary when scheme, IP host, and path match.
	return strings.EqualFold(u1.Scheme, u2.Scheme) &&
		strings.EqualFold(u1.Hostname(), u2.Hostname()) &&
		u1.EscapedPath() == u2.EscapedPath() &&
		u1.RawQuery == u2.RawQuery
}

func parseOAuthTokenParams(r *http.Request) map[string]string {
	out := map[string]string{}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var rawMap map[string]string
		if json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&rawMap) == nil {
			return rawMap
		}
		return out
	}
	if r.ParseForm() == nil {
		for k, vals := range r.PostForm {
			if len(vals) > 0 {
				out[k] = vals[0]
			}
		}
		for k, vals := range r.Form {
			if _, exists := out[k]; !exists && len(vals) > 0 {
				out[k] = vals[0]
			}
		}
	}
	return out
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, code, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func renderOAuthConsentHTML(client oauthClientRecord, session *sessionRecord, redirectURI, responseType, scope, state, codeChallenge, codeChallengeMethod, csrf string) string {
	roleLabel := "none"
	if len(session.Roles) > 0 {
		roleLabel = strings.Join(session.Roles, ", ")
	}
	scopeLabel := scope
	if scopeLabel == "" {
		scopeLabel = "default access"
	}
	hidden := func(k, v string) string {
		return fmt.Sprintf(`<input type="hidden" name="%s" value="%s">`, html.EscapeString(k), html.EscapeString(v))
	}
	return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorize application — Tako</title>` + signInStyles + `
</head>
<body>
<main class="card">
  <div class="eyebrow">TAKO // OAUTH 2.1</div>
  <h1>Authorize ` + html.EscapeString(client.ClientName) + `</h1>
  <p class="sub">Signed in as <strong>` + html.EscapeString(session.Email) + `</strong> (roles: ` + html.EscapeString(roleLabel) + `)</p>
  <p class="sub">Requested scopes: <code>` + html.EscapeString(scopeLabel) + `</code></p>
  <form method="POST" action="` + html.EscapeString(routes.OAuthAuthorize) + `" class="auth-form">` +
		hidden("client_id", client.ClientID) +
		hidden("redirect_uri", redirectURI) +
		hidden("response_type", responseType) +
		hidden("scope", scope) +
		hidden("state", state) +
		hidden("code_challenge", codeChallenge) +
		hidden("code_challenge_method", codeChallengeMethod) +
		hidden("csrf_token", csrf) + `
    <button type="submit" name="decision" value="approve" class="btn btn-primary">Approve access</button>
    <button type="submit" name="decision" value="deny" class="btn">Deny</button>
  </form>
</main>
</body>
</html>`
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomBase64URL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
