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

// The entries POST /v1/billing/run puts in `errors`. api/openapi.yaml names
// each one in the 206 description.
const (
	// RunErrSubscription is a subscription that could not be billed; %s is
	// its id.
	RunErrSubscription = "subscription %s: billing failed"
	// RunErrStopped is a run that stopped before it reached every due
	// subscription: the due list could not be read, or the request ended.
	RunErrStopped = "billing run failed"
	// RunErrAudit is a run whose audit record could not be written.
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
		// Refuse a request with no tenant (403). It must never reach
		// RunCycle, which bills every tenant and is for the scheduler only.
		// Every key and session carries a tenant (ADR-133); this fails closed
		// on a request that has none anyway.
		respond.Forbidden(w, r, "billing run requires a key scoped to one account")
		return
	}

	// Run as a job, like the scheduled run: drop the time bound to the
	// request (clock.WithoutInstant), so each subscription binds its own
	// current time when it is billed.
	generated, failures := h.engine.RunCycleForTenant(clock.WithoutInstant(r.Context()), tenantID, 50)

	// Full detail (pq constraint names, Stripe internals) goes to the server log
	// only; the API caller gets its own subscription ids + a generic class. Even
	// a tenant's OWN raw errors leak DB/provider internals, so they are stripped.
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

	// Write an audit row for the operator's trigger (ADR-090). The finalize
	// rows the run writes per invoice are the same whether the scheduler or
	// an operator started the run, so they cannot say who started it.
	//
	// The row has its own transaction, written after the run. The route has
	// no transaction to share: each invoice already committed inside the
	// engine. The row records what the run did, the invoice count, which is
	// known only after it returns. A successful Log marks the
	// request as audited for the AuditCoverage detector.
	if aw := h.engine.auditWriter(); aw != nil {
		if err := aw.Log(r.Context(), tenantID, domain.AuditActionRun, "billing", "", "", map[string]any{
			"action":           "cycle_run_triggered",
			"invoices_created": generated,
			"failures":         len(failures),
		}); err != nil {
			// Log the failure and tell the caller the trigger was not
			// recorded (RunErrAudit); never drop the error (ADR-090). The run
			// has committed, so the response keeps its invoice count; a 500
			// would say it failed. The request stays unmarked, so the
			// AuditCoverage detector counts a mutation with no audit row.
			slog.ErrorContext(r.Context(), "billing run: audit trigger row failed",
				"tenant_id", tenantID, "error", err)
			errStrings = append(errStrings, RunErrAudit)
		}
	}

	// Status keys off the surfaced error list, not the failure slice: an
	// unrecorded trigger is a partial outcome too, and a 200 alongside a
	// non-empty `errors` array would be a lie.
	status := http.StatusOK
	if len(errStrings) > 0 {
		status = http.StatusPartialContent
	}
	respond.JSON(w, r, status, map[string]any{
		"invoices_generated": generated,
		"errors":             errStrings,
	})
}
