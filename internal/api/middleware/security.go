package middleware

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gethardcount/hardcount/internal/api/respond"
)

// SecurityHeaders adds the usual security headers to every response. appEnv is
// config.Config.Env.
func SecurityHeaders(appEnv string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Tell browsers to use only HTTPS, except in local development.
			if appEnv != "local" {
				w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}

			// Stop browsers from guessing the content type.
			w.Header().Set("X-Content-Type-Options", "nosniff")

			// Do not let another site show this one in a frame.
			w.Header().Set("X-Frame-Options", "DENY")

			// Do not let anyone store an answer, because it can hold financial
			// data.
			w.Header().Set("Cache-Control", "no-store")

			// Do not tell other sites the full address of a page.
			w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")

			next.ServeHTTP(w, r)
		})
	}
}

// MetricsAuth asks for the token METRICS_TOKEN on /metrics. Without one set,
// /metrics is open in development and answers 401 in production: the metrics
// say much about the business, and each read costs database queries. The
// server still starts, because not everyone reads metrics. appEnv is
// config.Config.Env.
func MetricsAuth(appEnv, token string, next http.Handler) http.Handler {
	prod := appEnv == "production"
	if token == "" && prod {
		slog.Warn("METRICS_TOKEN not set — /metrics answers 401 in production. Set METRICS_TOKEN and have Prometheus send it as a bearer token")
	}

	unauthorized := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		respond.Unauthorized(w, r, "metrics need the METRICS_TOKEN bearer token")
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Decide this before the comparison below, because an empty token
		// equals an empty bearer.
		if token == "" {
			if prod {
				unauthorized(w, r)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// Compare in constant time, so that the time does not show how much of
		// the token was right.
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			unauthorized(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}
