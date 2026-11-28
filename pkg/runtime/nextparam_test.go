package runtime

// CR1: ?next= is the one piece of attacker-controlled text tako's own
// pages interpolate, and it reached three sinks with three different
// escapes — two of them absent.
//
// The origin guard is one function, and these are its rules. The
// per-sink escaping is tested through the pages themselves, because a
// correct safeNext cannot save a sink that forgets to escape: a path
// may legally contain a quote or an angle bracket.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSafeNextAdmitsOnlySameOriginPaths(t *testing.T) {
	for _, ok := range []string{"/", "/write", "/a/b?c=d", "/p/1#top"} {
		if got := safeNext(ok); got != ok {
			t.Errorf("safeNext(%q) = %q, want it kept", ok, got)
		}
	}
	for _, bad := range []string{
		"",
		"write",                // relative: not ours to resolve
		"https://evil.example", //
		"//evil.example",       // protocol-relative IS absolute to a browser
		`/\evil.example`,       // browsers normalise \ to / right after a slash
		"/\t/evil.example",     // control chars are stripped first, leaving //
		"javascript:alert(1)",  //
		"\n/write",             //
	} {
		if got := safeNext(bad); got != "/" {
			t.Errorf("safeNext(%q) = %q, want %q", bad, got, "/")
		}
	}
}

func TestTheDevSignInPageEscapesNext(t *testing.T) {
	t.Setenv("TAKO_BACKEND", "local")
	w := httptest.NewRecorder()
	SignInPage("email").ServeHTTP(w, httptest.NewRequest("GET",
		`/_tako/signin?next=/%22%3E%3Cscript%3Ealert(1)%3C/script%3E`, nil))
	if body := w.Body.String(); strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("next escaped into markup:\n%s", lineWith(body, "alert(1)"))
	}
}

func TestTheCloudSignInPageEscapesNext(t *testing.T) {
	cloudSignIn(t)
	// A </script> inside a JS string literal still ends the script
	// ELEMENT: %q escapes quotes and backslashes, and neither of those
	// is what closes a <script>.
	w := httptest.NewRecorder()
	SignInPage("google").ServeHTTP(w, httptest.NewRequest("GET",
		`/_tako/signin?next=/%3C/script%3E%3Cscript%3Ealert(1)%3C/script%3E`, nil))
	body := w.Body.String()
	if strings.Contains(body, "</script><script>alert(1)</script>") {
		t.Errorf("next broke out of the script block:\n%s", lineWith(body, "alert(1)"))
	}
	if !strings.Contains(body, "const next =") {
		t.Error("the page no longer carries a next binding at all")
	}
}

func TestTheCloudSignInPageRefusesAnotherOrigin(t *testing.T) {
	cloudSignIn(t)
	w := httptest.NewRecorder()
	SignInPage("google").ServeHTTP(w, httptest.NewRequest("GET",
		`/_tako/signin?next=//evil.example/`, nil))
	if strings.Contains(w.Body.String(), "evil.example") {
		t.Errorf("a protocol-relative next survived:\n%s", lineWith(w.Body.String(), "evil.example"))
	}
}

// The sign-in pages are the one place tako wrote every byte, so they
// can carry an ENFORCING policy where an app's own pages cannot.
//
// It is deliberately narrow: script-src, object-src and base-uri, and
// nothing else. A default-src here would have to predict every endpoint
// the Identity Platform SDK talks to, and a policy that breaks sign-in
// is worse than the reflected script it was guarding against. These
// three are what an injected script needs.
func TestTakosOwnSignInPagesEnforceAScriptPolicy(t *testing.T) {
	cloudSignIn(t)
	w := httptest.NewRecorder()
	SignInPage("google").ServeHTTP(w, httptest.NewRequest("GET", "/_tako/signin", nil))
	csp := w.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("no enforcing CSP on the one page where a reflected script reads a password")
	}
	for _, want := range []string{"script-src", "https://www.gstatic.com", "https://apis.google.com", "'nonce-", "object-src 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q is missing %q", csp, want)
		}
	}
	if !strings.Contains(w.Body.String(), `<meta name="viewport" content="width=device-width, initial-scale=1">`) {
		t.Error("cloud sign-in page is missing responsive viewport meta tag")
	}
	// The nonce is per response, or it is not a nonce.
	first := w.Header().Get("Content-Security-Policy")
	w2 := httptest.NewRecorder()
	SignInPage("google").ServeHTTP(w2, httptest.NewRequest("GET", "/_tako/signin", nil))
	if first == w2.Header().Get("Content-Security-Policy") {
		t.Error("the same nonce twice is a constant an injected script can name")
	}
	// The page's own inline script must carry it, or the page is broken.
	if !strings.Contains(w2.Body.String(), "<script nonce=") {
		t.Error("the page's inline script has no nonce — the policy would block tako's own sign-in")
	}
	// It must use the same-origin activeAuthDomain (location.host) and proactively
	// initialize _popupRedirectResolver on page load.
	if !strings.Contains(w2.Body.String(), `firebase.initializeApp({apiKey: apiKey, authDomain: activeAuthDomain, projectId: projectId})`) {
		t.Error("cloud sign-in page must initialize Firebase with same-origin activeAuthDomain")
	}
	if !strings.Contains(w2.Body.String(), `_popupRedirectResolver._initialize`) {
		t.Error("cloud sign-in page must proactively initialize _popupRedirectResolver on page load")
	}
}

// The dev page is pure HTML — no script at all — so its policy is the
// strict one.
func TestTheDevSignInPageForbidsScriptEntirely(t *testing.T) {
	t.Setenv("TAKO_BACKEND", "local")
	w := httptest.NewRecorder()
	SignInPage("email").ServeHTTP(w, httptest.NewRequest("GET", "/_tako/signin", nil))
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'none'") {
		t.Errorf("the dev sign-in page runs no script; its CSP should say so, got %q", csp)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFirebaseAuthProxyServesSameOriginAuthHandler(t *testing.T) {
	origTransport := firebaseAuthProxyTransport
	firebaseAuthProxyTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		hdr.Set("X-Frame-Options", "SAMEORIGIN")
		hdr.Set("Content-Type", "text/html; charset=utf-8")
		body := "proxied:" + r.Host + r.URL.Path + "?" + r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	defer func() { firebaseAuthProxyTransport = origTransport }()

	t.Setenv("TAKO_BACKEND", "gcp")
	t.Setenv("TAKO_AUTH_DOMAIN", "tako-shortwave.firebaseapp.com")

	h := Reserved(http.NotFoundHandler(), http.NotFoundHandler())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/__/auth/handler?apiKey=test-key&authType=signInViaPopup", nil)
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("GET /__/auth/handler status = %d, want 200", w.Code)
	}
	if w.Header().Get("X-Frame-Options") != "" {
		t.Fatalf("expected X-Frame-Options to be stripped for same-origin /__/auth/iframe, got %q", w.Header().Get("X-Frame-Options"))
	}
	if !strings.Contains(w.Body.String(), "proxied:tako-shortwave.firebaseapp.com/__/auth/handler?apiKey=test-key&authType=signInViaPopup") {
		t.Fatalf("unexpected proxy body: %q", w.Body.String())
	}
}

func cloudSignIn(t *testing.T) {
	t.Helper()
	t.Setenv("TAKO_BACKEND", "gcp")
	t.Setenv("TAKO_AUTH_APIKEY", "k")
	t.Setenv("TAKO_AUTH_DOMAIN", "d")
	t.Setenv("TAKO_PROJECT", "p")
}

func lineWith(body, needle string) string {
	for _, l := range strings.Split(body, "\n") {
		if strings.Contains(l, needle) {
			return l
		}
	}
	return "(not present)"
}
