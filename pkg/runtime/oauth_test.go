package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	tako "github.com/gsandoval/tako"
	"github.com/gsandoval/tako/internal/routes"
	"github.com/gsandoval/tako/pkg/backends"
)

func TestOAuth21PKCEFullLifecycleAndSecurity(t *testing.T) {
	tako.NewTestApp(t)
	t.Cleanup(func() { oauthEnabled.Store(false) })

	ep := tako.API("GET /whoami", func(ctx tako.Ctx, _ struct{}) (map[string]any, error) {
		u := ctx.User()
		return map[string]any{"uid": u.ID, "email": u.Email, "roles": u.Roles}, nil
	}, tako.Route{SignIn: true, Tool: "Inspect caller identity"})

	appMux := http.NewServeMux()
	appMux.Handle("GET /whoami", JSONHandler(ep, nil, RequireAuth()))

	takoMux := http.NewServeMux()
	takoMux.Handle(routes.PatternSession, SessionHandler("google", "email"))
	takoMux.Handle(routes.PatternMCP, MCPHandler(appMux, MCPToolSpec{
		Name:         "whoami",
		Description:  "Inspect caller identity",
		Route:        "GET /whoami",
		RequiresAuth: true,
	}))
	MountOAuth(takoMux, "google", "email")
	srv := Reserved(takoMux, appMux)

	// 1. Metadata discovery (RFC 9728 & RFC 8414) via Reserved wrapper.
	prRec := httptest.NewRecorder()
	srv.ServeHTTP(prRec, httptest.NewRequest(http.MethodGet, "https://store.example.com"+routes.WellKnownProtectedResource, nil))
	if prRec.Code != http.StatusOK || !strings.Contains(prRec.Body.String(), `"authorization_servers":["https://store.example.com"]`) {
		t.Fatalf("RFC 9728 unexpected: %d %s", prRec.Code, prRec.Body.String())
	}

	asRec := httptest.NewRecorder()
	srv.ServeHTTP(asRec, httptest.NewRequest(http.MethodGet, "https://store.example.com"+routes.WellKnownAuthServer, nil))
	if asRec.Code != http.StatusOK || !strings.Contains(asRec.Body.String(), `"code_challenge_methods_supported":["S256"]`) {
		t.Fatalf("RFC 8414 unexpected: %d %s", asRec.Code, asRec.Body.String())
	}

	// 2. DCR redirect URI validation (RFC 7591).
	for _, badURI := range []string{"http://evil.example.com/cb", "javascript:alert(1)", "https://ok.example.com/cb#frag", "http://localhost/cb"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, routes.OAuthRegister, strings.NewReader(`{"client_name":"Bad","redirect_uris":["`+badURI+`"]}`))
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("redirect_uri %q accepted with status %d, want 400", badURI, rec.Code)
		}
	}

	regRec := httptest.NewRecorder()
	srv.ServeHTTP(regRec, httptest.NewRequest(http.MethodPost, routes.OAuthRegister,
		strings.NewReader(`{"client_name":"MechaDrop CLI","redirect_uris":["http://127.0.0.1:4321/cb","http://[::1]:4321/cb"]}`)))
	if regRec.Code != http.StatusCreated {
		t.Fatalf("DCR status = %d, want 201: %s", regRec.Code, regRec.Body.String())
	}
	var regRes struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regRes); err != nil || regRes.ClientID == "" {
		t.Fatalf("invalid DCR response: %s", regRec.Body.String())
	}

	verifier := "super-secret-pkce-verifier-string-with-sufficient-entropy-0123456789"
	challenge := pkceS256(verifier)
	redirURI := "http://127.0.0.1:4321/cb"
	authQuery := "response_type=code&client_id=" + url.QueryEscape(regRes.ClientID) +
		"&redirect_uri=" + url.QueryEscape(redirURI) +
		"&scope=" + url.QueryEscape("openid email mcp") +
		"&state=xyz123&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256"

	// 3. Unauthenticated authorize redirects to /_tako/signin?next=... (and safeNext preserves it).
	unauthAuthz := httptest.NewRecorder()
	srv.ServeHTTP(unauthAuthz, httptest.NewRequest(http.MethodGet, routes.OAuthAuthorize+"?"+authQuery, nil))
	if unauthAuthz.Code != http.StatusFound {
		t.Fatalf("unauthenticated authorize status = %d, want 302", unauthAuthz.Code)
	}
	loc := unauthAuthz.Header().Get("Location")
	if !strings.HasPrefix(loc, routes.SignIn+"?next=") {
		t.Fatalf("unexpected signin redirect: %s", loc)
	}
	uLoc, _ := url.Parse(loc)
	if safeNext(uLoc.Query().Get("next")) != routes.OAuthAuthorize+"?"+authQuery {
		t.Fatalf("safeNext stripped authorize next target: %q", safeNext(uLoc.Query().Get("next")))
	}

	// 4. Create user + session, render consent screen, verify CSRF + Approve.
	ctx := context.Background()
	users := usersStore(ctx)
	userRec, err := users.Create(ctx, backends.NewUserSpec{Email: "memo@example.com", Password: "secret", Name: "Memo", Roles: []string{"admin"}})
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	sess, err := mintSession(ctx, tako.User{ID: userRec.ID, Email: userRec.Email, Name: "Memo", Roles: userRec.Roles})
	if err != nil {
		t.Fatalf("mintSession: %v", err)
	}

	consentReq := httptest.NewRequest(http.MethodGet, routes.OAuthAuthorize+"?"+authQuery, nil)
	consentReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess.ID})
	consentRec := httptest.NewRecorder()
	srv.ServeHTTP(consentRec, consentReq)
	if consentRec.Code != http.StatusOK || !strings.Contains(consentRec.Body.String(), "MechaDrop CLI") || !strings.Contains(consentRec.Body.String(), "memo@example.com") {
		t.Fatalf("consent render failed: %d %s", consentRec.Code, consentRec.Body.String())
	}

	var csrfCookie *http.Cookie
	for _, c := range consentRec.Result().Cookies() {
		if c.Name == oauthCSRFCookie {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatal("expected _tako_oauth_csrf cookie on consent GET")
	}

	// Bad CSRF fails with 403.
	badApprove := httptest.NewRequest(http.MethodPost, routes.OAuthAuthorize, strings.NewReader(authQuery+"&csrf_token=wrong&decision=approve"))
	badApprove.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badApprove.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess.ID})
	badApprove.AddCookie(csrfCookie)
	badApproveRec := httptest.NewRecorder()
	srv.ServeHTTP(badApproveRec, badApprove)
	if badApproveRec.Code != http.StatusForbidden {
		t.Fatalf("bad CSRF approve status = %d, want 403", badApproveRec.Code)
	}

	// Valid CSRF approves and issues code.
	approve := httptest.NewRequest(http.MethodPost, routes.OAuthAuthorize, strings.NewReader(authQuery+"&csrf_token="+url.QueryEscape(csrfCookie.Value)+"&decision=approve"))
	approve.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	approve.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess.ID})
	approve.AddCookie(csrfCookie)
	approveRec := httptest.NewRecorder()
	srv.ServeHTTP(approveRec, approve)
	if approveRec.Code != http.StatusFound {
		t.Fatalf("approve status = %d, want 302: %s", approveRec.Code, approveRec.Body.String())
	}
	cbURL, _ := url.Parse(approveRec.Header().Get("Location"))
	code := cbURL.Query().Get("code")
	if code == "" || cbURL.Query().Get("state") != "xyz123" {
		t.Fatalf("unexpected callback redirect: %s", approveRec.Header().Get("Location"))
	}

	// 5. Token exchange: reject bad PKCE, accept matching S256 verifier.
	badTokReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=authorization_code&code="+url.QueryEscape(code)+
			"&client_id="+url.QueryEscape(regRes.ClientID)+
			"&redirect_uri="+url.QueryEscape(redirURI)+
			"&code_verifier=wrong-verifier"))
	badTokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badTokRec := httptest.NewRecorder()
	srv.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusBadRequest {
		t.Fatalf("bad PKCE status = %d, want 400", badTokRec.Code)
	}

	tokReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=authorization_code&code="+url.QueryEscape(code)+
			"&client_id="+url.QueryEscape(regRes.ClientID)+
			"&redirect_uri="+url.QueryEscape(redirURI)+
			"&code_verifier="+url.QueryEscape(verifier)))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	srv.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token exchange failed: %d %s", tokRec.Code, tokRec.Body.String())
	}
	var tokRes struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokRes); err != nil || tokRes.AccessToken == "" || tokRes.RefreshToken == "" {
		t.Fatalf("invalid token response: %s", tokRec.Body.String())
	}

	// 6. Unauthenticated API + MCP calls return 401 with WWW-Authenticate resource_metadata.
	unauthAPI := httptest.NewRecorder()
	srv.ServeHTTP(unauthAPI, httptest.NewRequest(http.MethodGet, "https://store.example.com/whoami", nil))
	if unauthAPI.Code != http.StatusUnauthorized || !strings.Contains(unauthAPI.Header().Get("WWW-Authenticate"), `resource_metadata="https://store.example.com/.well-known/oauth-protected-resource"`) {
		t.Fatalf("unauthenticated API expected 401 + WWW-Authenticate, got %d hdr=%q", unauthAPI.Code, unauthAPI.Header().Get("WWW-Authenticate"))
	}

	unauthMCP := httptest.NewRecorder()
	srv.ServeHTTP(unauthMCP, httptest.NewRequest(http.MethodPost, "https://store.example.com"+routes.MCP, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)))
	if unauthMCP.Code != http.StatusUnauthorized || !strings.Contains(unauthMCP.Header().Get("WWW-Authenticate"), `resource_metadata="https://store.example.com/.well-known/oauth-protected-resource"`) {
		t.Fatalf("unauthenticated MCP expected 401 + WWW-Authenticate, got %d hdr=%q", unauthMCP.Code, unauthMCP.Header().Get("WWW-Authenticate"))
	}

	// Authenticated API & MCP calls succeed with Bearer token.
	authAPIReq := httptest.NewRequest(http.MethodGet, "https://store.example.com/whoami", nil)
	authAPIReq.Header.Set("Authorization", "Bearer "+tokRes.AccessToken)
	authAPI := httptest.NewRecorder()
	srv.ServeHTTP(authAPI, authAPIReq)
	if authAPI.Code != http.StatusOK || !strings.Contains(authAPI.Body.String(), `"memo@example.com"`) {
		t.Fatalf("Bearer API call failed: %d %s", authAPI.Code, authAPI.Body.String())
	}

	authMCPReq := httptest.NewRequest(http.MethodPost, "https://store.example.com"+routes.MCP,
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`))
	authMCPReq.Header.Set("Authorization", "Bearer "+tokRes.AccessToken)
	authMCP := httptest.NewRecorder()
	srv.ServeHTTP(authMCP, authMCPReq)
	if authMCP.Code != http.StatusOK || !strings.Contains(authMCP.Body.String(), `"memo@example.com"`) {
		t.Fatalf("Bearer MCP call failed: %d %s", authMCP.Code, authMCP.Body.String())
	}

	// 7. Refresh rotation & replay family revocation.
	rotReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=refresh_token&refresh_token="+url.QueryEscape(tokRes.RefreshToken)+"&client_id="+url.QueryEscape(regRes.ClientID)))
	rotReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rotRec := httptest.NewRecorder()
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("refresh rotation failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotRes struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotRes)
	if rotRes.RefreshToken == tokRes.RefreshToken {
		t.Fatal("refresh token did not rotate")
	}

	// Replaying the spent refresh token revokes the ENTIRE family (even the new access & refresh tokens).
	replayReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=refresh_token&refresh_token="+url.QueryEscape(tokRes.RefreshToken)+"&client_id="+url.QueryEscape(regRes.ClientID)))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	replayRec := httptest.NewRecorder()
	srv.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("replay expected 400, got %d", replayRec.Code)
	}

	deadReq := httptest.NewRequest(http.MethodGet, "https://store.example.com/whoami", nil)
	deadReq.Header.Set("Authorization", "Bearer "+rotRes.AccessToken)
	deadRec := httptest.NewRecorder()
	srv.ServeHTTP(deadRec, deadReq)
	if deadRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected newest access token in revoked family to fail 401, got %d", deadRec.Code)
	}

	// 8. EndSessions revokes fresh tokens too.
	freshCode := randomBase64URL(16)
	if err := storeCodeForTest(ctx, regRes.ClientID, redirURI, userRec.ID, userRec.Email, "Memo", userRec.Roles, challenge, freshCode); err != nil {
		t.Fatal(err)
	}
	freshTokReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=authorization_code&code="+url.QueryEscape(freshCode)+
			"&client_id="+url.QueryEscape(regRes.ClientID)+
			"&redirect_uri="+url.QueryEscape(redirURI)+
			"&code_verifier="+url.QueryEscape(verifier)))
	freshTokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	freshTokRec := httptest.NewRecorder()
	srv.ServeHTTP(freshTokRec, freshTokReq)
	var freshRes struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(freshTokRec.Body.Bytes(), &freshRes)
	if err := StaleSessions(ctx, userRec.ID); err != nil {
		t.Fatalf("StaleSessions: %v", err)
	}
	if err := users.SetRoles(ctx, userRec.ID, []string{"admin", "moderator"}); err != nil {
		t.Fatalf("SetRoles: %v", err)
	}
	staleCallReq := httptest.NewRequest(http.MethodGet, "https://store.example.com/whoami", nil)
	staleCallReq.Header.Set("Authorization", "Bearer "+freshRes.AccessToken)
	staleCallRec := httptest.NewRecorder()
	srv.ServeHTTP(staleCallRec, staleCallReq)
	if staleCallRec.Code != http.StatusOK || !strings.Contains(staleCallRec.Body.String(), "moderator") {
		t.Fatalf("expected refreshed role after StaleSessions, got %d %s", staleCallRec.Code, staleCallRec.Body.String())
	}

	// RFC 7009 explicit revocation of access token.
	revReq := httptest.NewRequest(http.MethodPost, routes.OAuthRevoke, strings.NewReader("token="+url.QueryEscape(freshRes.AccessToken)))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec := httptest.NewRecorder()
	srv.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", revRec.Code)
	}
	revokedCall := httptest.NewRequest(http.MethodGet, "https://store.example.com/whoami", nil)
	revokedCall.Header.Set("Authorization", "Bearer "+freshRes.AccessToken)
	revokedCallRec := httptest.NewRecorder()
	srv.ServeHTTP(revokedCallRec, revokedCall)
	if revokedCallRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after /_tako/oauth/revoke, got %d", revokedCallRec.Code)
	}

	// EndSessions kills remaining tokens including refresh tokens.
	if err := EndSessions(ctx, userRec.ID); err != nil {
		t.Fatalf("EndSessions: %v", err)
	}
	endedRefreshReq := httptest.NewRequest(http.MethodPost, routes.OAuthToken, strings.NewReader(
		"grant_type=refresh_token&refresh_token="+url.QueryEscape(freshRes.RefreshToken)+"&client_id="+url.QueryEscape(regRes.ClientID)))
	endedRefreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	endedRefreshRec := httptest.NewRecorder()
	srv.ServeHTTP(endedRefreshRec, endedRefreshReq)
	if endedRefreshRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid_grant after EndSessions, got %d", endedRefreshRec.Code)
	}
}

func storeCodeForTest(ctx context.Context, clientID, redirectURI, uid, email, name string, roles []string, challenge, rawCode string) error {
	store := entityStore(ctx)
	hash := sha256Hex(rawCode)
	rec := oauthCodeRecord{
		ID:                  hash,
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		UID:                 uid,
		Email:               email,
		Name:                name,
		Roles:               roles,
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		FamilyID:            randomHex(8),
		ExpiresAt:           time.Now().UTC().Add(10 * time.Minute),
	}
	raw, _ := json.Marshal(rec)
	return store.Put(ctx, oauthCodeKind, hash, raw, nil)
}
