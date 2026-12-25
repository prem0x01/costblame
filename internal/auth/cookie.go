package auth

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SessionCookieName is the browser cookie that carries the session token.
const SessionCookieName = "costblame_session"

// CookieSecure reports whether the session cookie should carry the Secure
// attribute: when the request itself arrived over TLS, or when configured (a
// reverse proxy terminating TLS). X-Forwarded-Proto is deliberately not
// trusted: anyone who can reach the server directly could forge it.
func CookieSecure(r *http.Request, forced bool) bool { return forced || r.TLS != nil }

// NewSessionCookie builds the cookie for a fresh session.
func NewSessionCookie(token string, ttl time.Duration, secure bool) *http.Cookie {
	return &http.Cookie{
		Name: SessionCookieName, Value: token, Path: "/",
		MaxAge: int(ttl.Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	}
}

// ClearedSessionCookie builds a cookie that makes the browser drop the session.
func ClearedSessionCookie(secure bool) *http.Cookie {
	return &http.Cookie{
		Name: SessionCookieName, Value: "", Path: "/",
		MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	}
}

// ClientIP is the address the request came from, as seen by the server. It
// ignores X-Forwarded-For: honouring it without a configured trusted proxy would
// let a client choose its own address and so dodge the login throttle.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// SafeNext returns next if it is a local path that is safe to redirect to after
// login, and "/" otherwise. Anything that could leave the site (an absolute URL,
// "//host", a backslash trick, a control character) is rejected, so the login
// page cannot be used as an open redirect.
func SafeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	for _, r := range next {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	// Never bounce back into the auth pages: that would loop.
	switch u.Path {
	case "/login", "/logout", "/setup-admin":
		return "/"
	}
	return next
}
