package user

import "testing"

// TestBuildResetLink: the reset link is built only from DASHBOARD_BASE_URL,
// never from the request, so a poisoned Host header cannot send the token to
// another domain. A trailing / on the setting changes nothing. With the
// setting unset, no link is built.
func TestBuildResetLink(t *testing.T) {
	t.Run("uses configured base url", func(t *testing.T) {
		for _, base := range []string{"https://app.hardcount.dev", "https://app.hardcount.dev/"} {
			h := &Handler{dashboardBaseURL: base}
			link, ok := h.buildResetLink("tok_abc")
			if !ok {
				t.Fatalf("base %q: expected ok=true when base url is set", base)
			}
			if link != "https://app.hardcount.dev/reset-password?token=tok_abc" {
				t.Errorf("base %q: unexpected link: %q", base, link)
			}
		}
	})

	t.Run("fails safe when base url unset", func(t *testing.T) {
		h := &Handler{dashboardBaseURL: ""}
		link, ok := h.buildResetLink("tok_abc")
		if ok {
			t.Error("expected ok=false when base url is unset (no header fallback)")
		}
		if link != "" {
			t.Errorf("expected empty link, got %q", link)
		}
	})
}
