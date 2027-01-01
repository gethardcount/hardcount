package middleware

import (
	"net/http"
	"strings"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/session"
)

// CSRFGuard refuses a write that a browser sent from another site, because the
// browser adds the session cookie by itself. CORS does not stop that: the
// other site cannot read the answer, but the request still runs. Sign-in
// matters most, because it sets the cookie.
//
// GET, HEAD, OPTIONS and TRACE pass. For any other method, the first of these
// rules that fits decides:
//
//   - An API key without a session cookie passes, because a browser never adds
//     a key by itself. With a cookie too, the next rules decide. Otherwise a
//     made-up key would let the cookie through.
//   - Sec-Fetch-Site: same-origin and none pass, and cross-site is refused.
//     same-site passes only from a listed origin, so another subdomain is
//     refused.
//   - Without a known Sec-Fetch-Site, a listed Origin passes and any other is
//     refused. With neither header the request passes: every browser sends one
//     of them, so it did not come from a browser.
//
// allowedOrigins is CORS_ALLOWED_ORIGINS. A "*" in it allows no origin here.
// Use the guard on every group that takes the session cookie. ADR-093
// describes the attacks.
func CSRFGuard(allowedOrigins []string) func(http.Handler) http.Handler {
	allow := newOriginSet(allowedOrigins)
	return func(next http.Handler) http.Handler {
		return CrossSiteCheck{allow: allow, next: next}
	}
}

// CrossSiteCheck refuses a cross-site browser write. CSRFGuard makes it; its
// doc has the rule.
type CrossSiteCheck struct {
	allow originSet
	next  http.Handler
}

func (c CrossSiteCheck) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isSafeMethod(r.Method) || isExemptBearerRequest(r) {
		c.next.ServeHTTP(w, r)
		return
	}
	if isCrossSiteBrowserRequest(r, c.allow) {
		respond.Forbidden(w, r, "cross-site request blocked")
		return
	}
	c.next.ServeHTTP(w, r)
}

// isSafeMethod reports whether method is one of HTTP's safe methods. No route
// may change state on one: a cross-site top-level GET carries the Lax cookie.
func isSafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func isExemptBearerRequest(r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return false
	}
	if c, err := r.Cookie(session.CookieName); err == nil && c.Value != "" {
		return false
	}
	return true
}

func isCrossSiteBrowserRequest(r *http.Request, allow originSet) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "same-site":
		return !allow.has(r.Header.Get("Origin"))
	case "cross-site":
		return true
	}
	if strings.TrimSpace(r.Header.Get("Origin")) == "" {
		return false
	}
	return !allow.has(r.Header.Get("Origin"))
}
