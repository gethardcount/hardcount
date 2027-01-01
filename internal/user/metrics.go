package user

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/gethardcount/hardcount/internal/platform/telemetry"
)

// loginAttempts counts the sign-in attempts by how they ended:
//
//   - ok: signed in.
//   - bad_credentials: a wrong password or an unknown email.
//   - throttled: refused before the password was checked, after too many
//     attempts.
//   - refused: the right password, but the user has no workspace.
//   - error: the server failed.
//
// When bad_credentials or throttled rises, someone may be guessing passwords.
var loginAttempts *prometheus.CounterVec

func init() {
	loginAttempts = telemetry.RegisterCounterVec(prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_auth_login_total",
		Help: "Dashboard sign-in attempts by outcome: ok, bad_credentials, throttled (refused by the sign-in throttle before the password check), refused (the right password for a user who cannot sign in) or error (a server failure).",
	}, []string{"outcome"}))
	// Start every series at 0, so that an alert can read one before its first
	// attempt.
	for _, o := range []string{"ok", "bad_credentials", "throttled", "refused", "error"} {
		loginAttempts.WithLabelValues(o)
	}
}

func recordLogin(outcome string) { loginAttempts.WithLabelValues(outcome).Inc() }
