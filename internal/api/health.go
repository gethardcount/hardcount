package api

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// draining turns /health/ready into 503 while /health stays 200, so a
// load balancer stops sending traffic to a replica that is shutting down
// before it stops listening, and an orchestrator does not kill it early.
// Nothing clears it: the process is exiting.
var draining atomic.Bool

// SetDraining announces shutdown: readiness answers 503 from now on.
func SetDraining() { draining.Store(true) }

// handleHealth answers liveness. It never reads the database: a probe that
// did would restart every replica when Postgres is down.
func handleHealth(w http.ResponseWriter, r *http.Request) {
	respond.JSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

// readyLimit bounds the reads of one /health/ready.
const readyLimit = 3 * time.Second

// handleDeepHealth answers /health/ready. Its status is for the load
// balancer: 503 only when this replica cannot serve (draining, or the
// database unreachable). Whether the jobs run is in leader_status and
// hardcount_leader_last_tick_age_seconds (docs/ops/runbook/monitoring.md).
func handleDeepHealth(db *postgres.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyLimit)
		defer cancel()

		overallStatus := "ok"
		status := http.StatusOK
		checks := map[string]string{"api": "ok"}

		if draining.Load() {
			checks["api"] = "draining"
			respond.JSON(w, r, http.StatusServiceUnavailable, map[string]any{
				"status": "draining",
				"checks": checks,
			})
			return
		}

		// The route is public, and the driver's error names the database user,
		// database and host, so the body gets a fixed word and the log the rest.
		if err := db.Pool.PingContext(ctx); err != nil {
			slog.ErrorContext(ctx, "readiness: database ping failed", "error", err)
			checks["database"] = "error"
			overallStatus = "degraded"
			status = http.StatusServiceUnavailable
		} else {
			checks["database"] = "ok"
		}

		respond.JSON(w, r, status, map[string]any{
			"status": overallStatus,
			"checks": checks,
		})
	}
}
