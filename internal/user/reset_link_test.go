package user

import (
	"errors"
	"testing"
)

// TestBuildResetLink: the reset link is built only from DASHBOARD_BASE_URL,
// never from the request, so a poisoned Host header cannot send the token to
// another domain. A trailing / on the setting changes nothing. With the
// setting unset, no link is built.
func TestBuildResetLink(t *testing.T) {
	t.Run("uses configured base url", func(t *testing.T) {
		for _, base := range []string{"https://app.hardcount.dev", "https://app.hardcount.dev/"} {
			h := &Handler{dashboardBaseURL: base}
			link, err := h.buildResetLink("tok_abc")
			if err != nil {
				t.Fatalf("base %q: %v", base, err)
			}
			if link != "https://app.hardcount.dev/reset-password?token=tok_abc" {
				t.Errorf("base %q: unexpected link: %q", base, link)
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
