package billing

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// The texts POST /v1/billing/run puts in errors. api/openapi.yaml lists them.
const (
	// RunErrSubscription: a subscription could not be billed. %s is its ID.
	RunErrSubscription = "subscription %s: billing failed"
	// RunErrStopped: the run stopped early, because the list of due
	// subscriptions could not be read or the request ended.
	RunErrStopped = "billing run failed"
	// RunErrAudit: the run's audit row could not be written.
	RunErrAudit = "billing run completed but its audit record failed"
)

type Handler struct {
	engine *Engine
}

func NewHandler(engine *Engine) *Handler {
	return &Handler{engine: engine}
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/run", h.triggerCycle)
	return r
}

func (h *Handler) triggerCycle(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		// Refuse a request without a tenant. Every key and session has one
		// (ADR-133), so this should not happen. It must never lead to
		// RunCycle, which bills every tenant.
		respond.Forbidden(w, r, "billing run requires a key scoped to one account")
		return
	}

	// Drop the request's time from ctx, so each subscription is billed at its
	// own time, as in the scheduled run.
	generated, failures := h.engine.RunCycleForTenant(clock.WithoutInstant(r.Context()), tenantID, 50)

	// Log the causes, and answer only with the subscriptions' IDs. A cause can
	// hold database or Stripe internals.
	errStrings := make([]string, 0, len(failures))
	for _, f := range failures {
		slog.ErrorContext(r.Context(), "billing run: subscription failed",
			"tenant_id", tenantID,
			"subscription_id", f.SubscriptionID,
			"error", f.Err,
		)
		if f.SubscriptionID != "" {
			errStrings = append(errStrings, fmt.Sprintf(RunErrSubscription, f.SubscriptionID))
		} else {
			errStrings = append(errStrings, RunErrStopped)
		}
	}

	// Record that an operator started the run, and how many invoices it wrote
	// (ADR-090). The invoices' own audit rows do not say who started it. This
	// row is written after the run, in a transaction of its own, because each
	// invoice has already committed.
	if aw := h.engine.auditLogger; aw != nil {
		if err := aw.Log(r.Context(), tenantID, domain.AuditActionRun, "billing", "", "", map[string]any{
			"action":           "cycle_run_triggered",
			"invoices_created": generated,
			"failures":         len(failures),
		}); err != nil {
			// Report the failure in errors. A 500 would say the run failed,
			// and its invoices are saved.
			slog.ErrorContext(r.Context(), "billing run: audit trigger row failed",
				"tenant_id", tenantID, "error", err)
			errStrings = append(errStrings, RunErrAudit)
		}
	}

	// Answer 206 whenever errors is not empty, also when only the audit row
	// failed.
	status := http.StatusOK
	if len(errStrings) > 0 {
		status = http.StatusPartialContent
	}
	respond.JSON(w, status, map[string]any{
		"invoices_generated": generated,
		"errors":             errStrings,
	})
}
