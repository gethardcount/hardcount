package user

import (
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/session"
)

// TestBuildResetLink: the reset link is built only from DASHBOARD_BASE_URL,
// never from the request, so a poisoned Host header cannot send the token to
// another domain. A trailing / on the setting changes nothing, and a query
// on it stays beside the token. With the setting unset, no link is built.
func TestBuildResetLink(t *testing.T) {
	t.Run("uses configured base url", func(t *testing.T) {
		for _, c := range []struct{ base, want string }{
			{"https://app.hardcount.dev", "https://app.hardcount.dev/reset-password?token=tok_abc"},
			{"https://app.hardcount.dev/", "https://app.hardcount.dev/reset-password?token=tok_abc"},
			{"https://app.hardcount.dev/dash?tenant=a", "https://app.hardcount.dev/dash/reset-password?tenant=a&token=tok_abc"},
		} {
			h := NewHandler(nil, session.CookieConfig{}, nil, c.base, false)
			link, err := h.buildResetLink("tok_abc")
			if err != nil || link != c.want {
				t.Errorf("base %q: link %q, %v; want %q", c.base, link, err, c.want)
			}
		}
	})

	t.Run("fails safe when base url unset", func(t *testing.T) {
		h := &Handler{dashboardBaseURL: ""}
		link, err := h.buildResetLink("tok_abc")
		if !errors.Is(err, errNoDashboardBaseURL) {
			t.Errorf("err = %v, want errNoDashboardBaseURL when base url is unset (no header fallback)", err)
		}
		if link != "" {
			t.Errorf("expected empty link, got %q", link)
		}
	})
}
