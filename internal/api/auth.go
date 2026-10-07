package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/prem0x01/costblame/internal/auth"
)

// isPublicRoute reports whether the mux route a request resolves to is served
// without signing in. It takes the registered pattern, not the URL path: judging
// by path prefix would let lookalike paths such as GET /webhooks/github (no such
// GET route) fall through to a catch-all and reach a private page.
//
// Public: webhook receivers (POST only; they verify their own HMAC or token),
// the health probe, the UI's embedded static assets, and the pages you must be
// able to reach to sign in or to do first-run setup. An empty pattern (no route,
// or method not allowed) is private.
func isPublicRoute(pattern string) bool {
	switch pattern {
	case "GET /healthz", "GET /login", "POST /login", "GET /setup-admin", "POST /setup-admin":
		return true
	}
	return strings.HasPrefix(pattern, "GET /static/") || strings.HasPrefix(pattern, "POST /webhooks/")
}

// isLoginForm reports whether a public route is a form that changes state and so
// needs the cross-site check: login CSRF (forcing a victim to sign in as the
// attacker) and forced first-run setup are real attacks even though the routes
// are public.
func isLoginForm(pattern string) bool {
	return pattern == "POST /login" || pattern == "POST /setup-admin"
}

func isAPIRoute(pattern string) bool { return strings.Contains(pattern, " /api/") }
func isAdminRoute(pattern string) bool {
	return strings.Contains(pattern, " /admin/") || strings.Contains(pattern, " /api/admin/")
}

// guard is the gate in front of every route.
//
// With a user service (the normal case) a browser signs in through /login and
// carries a session cookie; the API token remains valid for /api only, as a
// machine credential for scripts. Without a service (legacy single-token mode)
// the token alone protects everything, as before accounts existed.
type guard struct {
	token  [sha256.Size]byte
	hasTok bool
	svc    *auth.Service
	secure bool
	mux    *http.ServeMux
}

// protect gates mux with a single shared token (legacy mode, no user accounts).
func protect(token string, mux *http.ServeMux) http.Handler {
	return newGuard(token, nil, false, mux)
}

func newGuard(token string, svc *auth.Service, secureCookies bool, mux *http.ServeMux) http.Handler {
	g := &guard{svc: svc, secure: secureCookies, mux: mux, hasTok: token != ""}
	g.token = sha256.Sum256([]byte(token))
	return g
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, pattern := g.mux.Handler(r)

	if isPublicRoute(pattern) {
		if isStateChanging(r.Method) && isLoginForm(pattern) && !sameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		g.mux.ServeHTTP(w, r)
		return
	}
	if g.svc == nil {
		g.legacy(w, r)
		return
	}

	id := g.identify(w, r, pattern)
	if id == nil {
		g.deny(w, r, pattern)
		return
	}
	if isStateChanging(r.Method) && !sameOrigin(r) {
		http.Error(w, "cross-origin request blocked", http.StatusForbidden)
		return
	}
	if isAdminRoute(pattern) && !id.IsAdmin() {
		http.Error(w, "administrators only", http.StatusForbidden)
		return
	}
	// Signed-in pages carry private data: never let a shared cache or the back
	// button after logout show them again.
	w.Header().Set("Cache-Control", "no-store")
	g.mux.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
}

// identify finds who is making the request: a valid session cookie, or, on API
// routes only, the API token.
func (g *guard) identify(w http.ResponseWriter, r *http.Request, pattern string) *auth.Identity {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil && c.Value != "" {
		id, err := g.svc.Authenticate(r.Context(), c.Value)
		switch {
		case err == nil:
			return id
		case errors.Is(err, auth.ErrNotAuthenticated):
			http.SetCookie(w, auth.ClearedSessionCookie(auth.CookieSecure(r, g.secure))) // stale: drop it
		default:
			slog.Error("auth: checking a session", "err", err)
		}
	}
	if isAPIRoute(pattern) && g.hasTok && g.tokenOK(r) {
		return &auth.Identity{APIToken: true}
	}
	return nil
}

// deny answers an unauthenticated request in the way its client can use.
func (g *guard) deny(w http.ResponseWriter, r *http.Request, pattern string) {
	setup, _ := g.svc.NeedsSetup(r.Context())
	login := "/login"
	if setup {
		login = "/setup-admin"
	}
	switch {
	case isAPIRoute(pattern):
		w.Header().Set("WWW-Authenticate", `Bearer realm="costblame"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}` + "\n"))
	case r.Header.Get("HX-Request") != "":
		// An htmx call (the dashboard polls every 15 seconds). A redirect would
		// make htmx swap the login page into the middle of the dashboard, so tell
		// the client to navigate instead.
		w.Header().Set("HX-Redirect", login)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		target := login
		if !setup {
			if next := auth.SafeNext(r.URL.RequestURI()); next != "/" {
				target += "?next=" + url.QueryEscape(next)
			}
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	default:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
}

// legacy is the single-token gate used when no user service is configured.
func (g *guard) legacy(w http.ResponseWriter, r *http.Request) {
	// Fail closed: an empty token would otherwise match an empty credential.
	if !g.hasTok {
		http.Error(w, "server has no API token configured", http.StatusServiceUnavailable)
		return
	}
	if !g.tokenOK(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="costblame", charset="UTF-8"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if isStateChanging(r.Method) && !sameOrigin(r) {
		http.Error(w, "cross-origin request blocked", http.StatusForbidden)
		return
	}
	g.mux.ServeHTTP(w, r)
}

// tokenOK reports whether r carries the API token, as a bearer token or as the
// password of HTTP Basic auth. Candidates are compared by SHA-256 digest in
// constant time, so neither the token's content nor its length leaks.
func (g *guard) tokenOK(r *http.Request) bool {
	var candidate string
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		candidate = strings.TrimPrefix(h, "Bearer ")
	} else if _, pass, ok := r.BasicAuth(); ok {
		candidate = pass
	} else {
		return false
	}
	got := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(got[:], g.token[:]) == 1
}

func isStateChanging(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// sameOrigin rejects requests a browser marks as cross-site. Non-browser
// clients (curl, scripts) send neither header and are allowed: they had to
// present credentials to get here. This mirrors Go's http.CrossOriginProtection,
// reimplemented because go.mod targets Go 1.22.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		// The browser vouches for it. Trust this over Origin: with our
		// Referrer-Policy of no-referrer, browsers send "Origin: null" on
		// perfectly legitimate same-origin form posts.
		return true
	case "":
		// Older browsers and non-browser clients: fall back to Origin below.
	default:
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}

// securityHeaders sets conservative browser hardening headers on every
// response. The CSP allows inline styles because htmx injects a small
// indicator stylesheet; scripts are restricted to same-origin files.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
				"frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}
