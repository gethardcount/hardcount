package subscription

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/timeline"
)

// PlanReader reads a plan: its interval, timing, currency and name.
type PlanReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
}

// PlanMeterReader reads a plan's meters: every meter the plan has ever had a
// price for, the conservative set the overlap guard compares (ADR-130).
// Implemented by *pricing.PostgresStore, wired in wire.go.
type PlanMeterReader interface {
	PlanMeterIDs(ctx context.Context, tenantID, planID string) ([]string, error)
}

// TenantLocator resolves the tenant's billing timezone, the zone the engine
// computes period boundaries in (ADR-058), so a subscription's period is
// shown in it. *billing.Engine satisfies it (TenantLocation). Optional: when
// unwired (narrow tests) the period is shown in UTC. A wired locator's read
// failure is an error, never UTC (P24).
type TenantLocator interface {
	TenantLocation(ctx context.Context, tenantID string) (*time.Location, error)
}

// auditRecorder is the narrow audit interface the subscription handler uses:
// Log to write operator-action rows and Query to read them back for the
// activity timeline. *audit.Logger satisfies it. Declared as an interface (vs
// the concrete logger) so the handler's audit metadata is unit-testable with
// a capturing fake.
type auditRecorder interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	Query(ctx context.Context, tenantID string, filter audit.QueryFilter) ([]domain.AuditEntry, int, error)
}

type Handler struct {
	svc         *Service
	tzLocator   TenantLocator
	auditLogger auditRecorder
	// invoiceLabels names the invoices activity rows link to (ADR-128).
	// Optional: unset, rows name no invoice by link.
	invoiceLabels InvoiceLabeler
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger configures audit logging for financial operations.
func (h *Handler) SetAuditLogger(l auditRecorder) { h.auditLogger = l }

// planIDsForAudit projects a sub's items into the audit metadata
// shape — same as the cancel handler's existing payload, so audit
// rows from create/cancel/etc carry a consistent plan-ids array.
func planIDsForAudit(sub domain.Subscription) []string {
	ids := make([]string, 0, len(sub.Items))
	for _, it := range sub.Items {
		ids = append(ids, it.PlanID)
	}
	return ids
}

// SetTenantLocator wires the tenant-billing-timezone resolver (the billing
// engine), the zone a subscription's period is shown in. When unset, UTC.
func (h *Handler) SetTenantLocator(l TenantLocator) { h.tzLocator = l }

// tenantLoc resolves the tenant billing timezone, UTC when unwired.
func (h *Handler) tenantLoc(ctx context.Context, tenantID string) (*time.Location, error) {
	if h.tzLocator == nil {
		return time.UTC, nil
	}
	return h.tzLocator.TenantLocation(ctx, tenantID)
}

// stampPeriodDisplay populates the computed CurrentBillingPeriodDisplay — the
// inclusive human period range ("Jun 1 – Jun 30"), anchored in the org's
// billing timezone (tenantLoc, ADR-077) so the displayed range matches the
// invoice and renders in the one timezone the org bills in. No-op when the sub
// has no current period. Called for every subscription response via respondSub.
//
// A timezone read failure leaves the field empty rather than rendering the
// range in the wrong zone; the response still goes out, since this runs after
// the handler's write has committed.
func (h *Handler) stampPeriodDisplay(ctx context.Context, sub *domain.Subscription) {
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodEnd != nil {
		loc, err := h.tenantLoc(ctx, sub.TenantID)
		if err != nil {
			slog.WarnContext(ctx, "subscription period display omitted: tenant timezone unreadable",
				"subscription_id", sub.ID, "error", err)
			return
		}
		sub.CurrentBillingPeriodDisplay = domain.FormatInclusivePeriod(
			*sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd, loc)
	}
}

// respondSub writes a single subscription as JSON, first stamping the computed
// period-display field. Every handler that returns a subscription goes through
// here so the display can't be forgotten on a new path.
func (h *Handler) respondSub(w http.ResponseWriter, r *http.Request, status int, sub domain.Subscription) {
	h.stampPeriodDisplay(r.Context(), &sub)
	respond.JSON(w, r, status, sub)
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/{id}", h.get)
	r.Post("/{id}/cancel", h.cancel)
	r.Post("/{id}/schedule-cancel", h.scheduleCancel)
	r.Delete("/{id}/scheduled-cancel", h.clearScheduledCancel)
	r.Put("/{id}/pause-collection", h.pauseCollection)
	r.Delete("/{id}/pause-collection", h.resumeCollection)
	r.Post("/{id}/retry-billing", h.retryBilling)

	// Billing thresholds — early-invoice (billing threshold) config. PUT writes the full
	// (amount, reset, items) triple; DELETE clears it. Idempotent.
	r.Put("/{id}/billing-thresholds", h.setBillingThresholds)
	r.Delete("/{id}/billing-thresholds", h.clearBillingThresholds)

	// An item's plan changes at the end of the period: PATCH schedules the
	// change, and DELETE .../pending-change cancels it.
	r.Patch("/{id}/items/{itemID}", h.updateItem)
	r.Delete("/{id}/items/{itemID}/pending-change", h.cancelPendingItemChange)
	r.Get("/{id}/timeline", h.activityTimeline)
	return r
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	// All of the create's writes run on the request's instant.
	ctx := r.Context()
	sub, err := h.svc.Create(ctx, tenantID, input)
	if err != nil {
		// A create that lost a deadlock or a lock wait (such as on the
		// customer-rules lock) may be sent again: nothing commits before its
		// one transaction, and once that commits it returns no error
		// (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription")
		return
	}

	// The create's audit row: its created_at is real time (when the operator
	// acted).
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionCreate, "subscription", sub.ID, sub.Code, map[string]any{
			"customer_id": sub.CustomerID,
			"plan_ids":    planIDsForAudit(sub),
		})
	}

	// subscription.created is enqueued IN the create tx (store-level
	// DispatchTx subset, 2026-07-05) — do not also fire it here.

	h.respondSub(w, r, http.StatusCreated, sub)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// ?billing=failing lists the subscriptions whose billing is failing
	// (ADR-119). It is a closed set: an unknown value is a 422, never an
	// unfiltered list that looks like "everything is failing".
	billing := r.URL.Query().Get("billing")
	if billing != "" && billing != ListBillingFailing {
		respond.ValidationField(w, r, "billing", `billing must be "failing" when set`)
		return
	}
	// ?collection=paused lists live subscriptions whose collection is
	// paused. Same closed-set rule as ?billing=.
	collection := r.URL.Query().Get("collection")
	if collection != "" && collection != ListCollectionPaused {
		respond.ValidationField(w, r, "collection", `collection must be "paused" when set`)
		return
	}
	// ?status= is a closed set too: an unknown value matched no row and
	// read as "none of those". The Paused tab sent status=paused and was
	// always empty (sweep E6).
	status := r.URL.Query().Get("status")
	switch domain.SubscriptionStatus(status) {
	case "", domain.SubscriptionActive, domain.SubscriptionCanceled:
	default:
		msg := "status must be one of active, canceled"
		if status == "paused" {
			msg += `; paused collection is not a status, use collection=paused`
		}
		respond.ValidationField(w, r, "status", msg)
		return
	}

	// ?sort and ?dir are a closed set (subscriptionSort): anything else is a 422
	// naming the allowed values, not the default order without a word.
	if err := subscriptionSort.Validate(r.URL.Query().Get("sort"), r.URL.Query().Get("dir")); err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	subs, total, err := h.svc.List(r.Context(), ListFilter{
		TenantID:   tenantID,
		CustomerID: r.URL.Query().Get("customer_id"),
		PlanID:     r.URL.Query().Get("plan_id"),
		Status:     status,
		Billing:    billing,
		Collection: collection,
		Search:     strings.TrimSpace(r.URL.Query().Get("search")),
		Limit:      page.Limit,
		Offset:     page.Offset,
		Sort:       r.URL.Query().Get("sort"),
		SortDir:    r.URL.Query().Get("dir"),
	})
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list subscriptions", "error", err)
		return
	}
	if subs == nil {
		subs = []domain.Subscription{}
	}
	for i := range subs {
		h.stampPeriodDisplay(r.Context(), &subs[i])
	}

	respond.List(w, r, subs, total)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := h.svc.Get(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "subscription")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get subscription", "error", err)
		return
	}

	h.respondSub(w, r, http.StatusOK, sub)
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, prorationCreditCents, err := h.svc.Cancel(r.Context(), tenantID, id)
	if err != nil {
		// A cancel whose subscription changed twice while it was priced wrote
		// nothing (ADR-139), and answers 409 concurrent_change here only:
		// dunning, which cancels through the service, still sees the error. It
		// may be sent again, as may a cancel that lost a deadlock or a lock
		// wait: the only thing either commits first is an ended period's
		// invoice, which the period CAS never bills twice (ADR-136).
		if errors.Is(err, ErrWatermarkMoved) {
			err = respond.ConcurrentChange()
		}
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription")
		return
	}

	// The cancel audit row rides the cancel transaction itself (ADR-090,
	// Service.Cancel emission), with the proration credit in its metadata —
	// dunning-driven cancels record identically instead of being invisible.
	_ = prorationCreditCents

	// subscription.canceled is enqueued IN the cancel tx (store-level
	// DispatchTx subset) — do not also fire it here.

	h.respondSub(w, r, http.StatusOK, sub)
}

// scheduleCancel schedules the subscription to cancel at the end of the
// current period. It takes no body. The current period is unaffected: its
// close bills it and cancels the subscription, and the response's derived
// cancel_effective_at states when. Calling it again on a scheduled
// subscription keeps the schedule, and sends subscription.cancel_scheduled
// and writes the audit row again. A 409 means the subscription is canceled,
// or was canceled while the request ran (re-read).
func (h *Handler) scheduleCancel(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := h.svc.ScheduleCancel(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	if h.auditLogger != nil {
		meta := map[string]any{
			"action":               domain.SubAuditCancelScheduled,
			"customer_id":          sub.CustomerID,
			"cancel_at_period_end": sub.CancelAtPeriodEnd,
		}
		// When it lands; the activity line shows it.
		if sub.CancelEffectiveAt != nil {
			meta["cancel_effective_at"] = sub.CancelEffectiveAt.UTC()
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, meta)
	}

	// subscription.cancel_scheduled is queued in the schedule's transaction
	// (PostgresStore.ScheduleCancellation).

	h.respondSub(w, r, http.StatusOK, sub)
}

// pauseCollection sets the Stripe-parity collection pause: billing goes on,
// and each period's invoice is kept as a draft, so it is not finalized,
// charged or dunned. It is the only pause: there is no POST /pause and no
// paused subscription status. Body must include behavior; v1 only accepts
// "keep_as_draft". resumes_at is optional — once it passes, the billing
// scheduler's resume sweep lifts the pause, dated at resumes_at. A period that ended before resumes_at closes first, as a
// draft.
func (h *Handler) pauseCollection(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input PauseCollectionInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	sub, err := h.svc.PauseCollection(r.Context(), tenantID, id, input)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	// subscription.collection_paused (triggered_by operator) is queued in
	// the pause's transaction (PostgresStore.SetPauseCollection).

	h.respondSub(w, r, http.StatusOK, sub)
}

// retryBilling is the operator's retry for a subscription whose billing is
// failing or parked (ADR-119). It clears the saved failure (with its audit row,
// in one transaction) and bills the subscription now.
//
// 200 carries the subscription, invoices_generated and still_due, and has
// three outcomes: billed (no billing_failure, still_due false); failed again
// and saved (billing_failure set); or the attempt did not complete and nothing
// was saved (no billing_failure, still_due true: unbilled, the next billing
// run attempts it). 409 billing_not_failing when there is nothing to retry.
// The audit row is the service's; the handler emits none.
func (h *Handler) retryBilling(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	res, err := h.svc.RetryBilling(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}
	h.stampPeriodDisplay(r.Context(), &res.Subscription)
	respond.JSON(w, r, http.StatusOK, map[string]any{
		"subscription":       res.Subscription,
		"invoices_generated": res.InvoicesGenerated,
		"still_due":          res.StillDue,
	})
}

// resumeCollection clears the collection-pause state. The store queues
// subscription.collection_resumed in the resume's transaction. Idempotent:
// with no active pause it answers 200 with the unchanged subscription, and
// nothing is queued or audited for the operator. A pause that had already
// lifted is resumed by the store, which queues the event with that pause's
// own trigger. Returns 404 only when the subscription itself doesn't exist.
func (h *Handler) resumeCollection(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, resumed, err := h.svc.ResumeCollection(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}
	if !resumed {
		// Collection was not paused: nothing resumed, nothing queued.
		audit.MarkSkip(r.Context())
		h.respondSub(w, r, http.StatusOK, sub)
		return
	}

	// Audit write now lives in Service.ResumeCollection so any future
	// non-handler caller also produces an entry. The service stamps
	// triggered_by="operator" because today's only caller is this
	// handler; engine's cycle-scan auto-resume writes its own audit row
	// with triggered_by="schedule" directly via Engine.SetAuditLogger.
	// subscription.collection_resumed (triggered_by operator) is queued in
	// the resume's transaction (PostgresStore.ClearPauseCollection).

	h.respondSub(w, r, http.StatusOK, sub)
}

// setBillingThresholds writes the early-invoice (billing threshold) config onto a
// subscription. Body shape:
//
//	{
//	  "amount_gte": 50000,                    // optional, integer cents
//	  "item_thresholds": [                    // optional, always-array
//	    {"subscription_item_id": "si_xxx", "usage_gte": "1000"}
//	  ]
//	}
//
// At least one of amount_gte or item_thresholds must be supplied. Returns
// 422 on validation failure (terminal sub, unknown item id, negative
// usage_gte, multi-currency item set, an unknown field such as the removed
// reset_billing_cycle, etc). A fire always keeps the billing period.
//
// Replaces the full set on every call: the per-item rows for any item not
// in the new slice are deleted by the store.
func (h *Handler) setBillingThresholds(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input BillingThresholdsInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	// Multi-currency check: read the sub's items, fetch each item's plan, and
	// reject when the set spans more than one currency. A threshold expressed in cents only makes sense against a
	// single-currency line set. The one currency rides the audit row, so the
	// activity line can show the amount as money (ADR-128, B9).
	var thresholdCurrency string
	if h.svc.plans != nil {
		// A read error fails the request: skipping it would let a cents
		// threshold onto a mixed-currency sub.
		sub, gerr := h.svc.Get(r.Context(), tenantID, id)
		if gerr != nil {
			respond.FromError(w, r, gerr, "subscription")
			return
		}
		if len(sub.Items) > 0 {
			seen := make(map[string]struct{}, 2)
			for _, it := range sub.Items {
				p, perr := h.svc.plans.GetPlan(r.Context(), tenantID, it.PlanID)
				if perr != nil {
					respond.FromError(w, r, fmt.Errorf("get plan %s: %w", it.PlanID, perr), "plan")
					return
				}
				if p.Currency != "" {
					seen[p.Currency] = struct{}{}
				}
			}
			if len(seen) > 1 {
				respond.ValidationField(w, r, "billing_thresholds",
					"billing thresholds are not supported on multi-currency subscriptions")
				return
			}
			for c := range seen {
				thresholdCurrency = c
			}
		}
	}

	sub, err := h.svc.SetBillingThresholds(r.Context(), tenantID, id, input)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	if h.auditLogger != nil {
		meta := map[string]any{
			"action":               domain.SubAuditThresholdsSet,
			"customer_id":          sub.CustomerID,
			"amount_gte":           input.AmountGTE,
			"item_threshold_count": len(input.ItemThresholds),
		}
		if thresholdCurrency != "" {
			meta["currency"] = thresholdCurrency
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, meta)
	}

	h.respondSub(w, r, http.StatusOK, sub)
}

// clearBillingThresholds removes any threshold configuration on a
// subscription. Idempotent — clearing on a sub that has no threshold returns
// 200 with the unchanged subscription. Returns 404 only when the
// subscription itself doesn't exist.
func (h *Handler) clearBillingThresholds(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := h.svc.ClearBillingThresholds(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, map[string]any{
			"action":      domain.SubAuditThresholdsCleared,
			"customer_id": sub.CustomerID,
		})
	}

	h.respondSub(w, r, http.StatusOK, sub)
}

// clearScheduledCancel removes any prior schedule. The store queues
// subscription.cancel_cleared in the clear's transaction. Idempotent:
// clearing a row that has no pending cancel answers 200 with the unchanged
// subscription, and nothing is audited or queued, since nothing changed.
// Returns 404 only when the subscription itself doesn't exist.
func (h *Handler) clearScheduledCancel(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, cleared, err := h.svc.ClearScheduledCancel(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}
	if !cleared {
		audit.MarkSkip(r.Context())
		h.respondSub(w, r, http.StatusOK, sub)
		return
	}

	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, map[string]any{
			"action":      domain.SubAuditCancelCleared,
			"customer_id": sub.CustomerID,
		})
	}

	// subscription.cancel_cleared is queued in the clear's transaction
	// (PostgresStore.ClearScheduledCancellation).

	h.respondSub(w, r, http.StatusOK, sub)
}

// updateItem schedules a plan change on one item, for the end of the current
// period. The body takes new_plan_id only; any other field is refused, naming
// it. The close of the period applies the change, after it bills the ended
// period on the item's current plan.
func (h *Handler) updateItem(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	subID := chi.URLParam(r, "id")
	itemID := chi.URLParam(r, "itemID")

	var input PlanChangeInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	ctx := r.Context()

	// Close an ended, unbilled period first, so the change is scheduled for
	// the end of the period that is running (Service.CloseEndedPeriodFirst).
	if _, err := h.svc.CloseEndedPeriodFirst(ctx, tenantID, subID); err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	result, err := h.svc.SchedulePlanChange(ctx, tenantID, subID, itemID, input)
	if err != nil {
		// A change that lost a deadlock or a lock wait may be sent again: the
		// only thing it commits first is CloseEndedPeriodFirst's invoice,
		// which the period CAS never bills twice, and the change returns no
		// error once its transaction has committed (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription item")
		return
	}

	if h.auditLogger != nil {
		payload := map[string]any{
			"action":  domain.SubAuditItemPlanChanged,
			"item_id": result.Item.ID,
			// The item keeps its plan until the change takes effect.
			"old_plan_id": result.Item.PlanID,
			"new_plan_id": input.NewPlanID,
		}
		// The boundary the change lands on.
		if result.Item.PendingPlanEffectiveAt != nil {
			payload["effective_at"] = result.Item.PendingPlanEffectiveAt.UTC()
		}
		// The row's label is the sub's code.
		code := ""
		if s, err := h.svc.Get(ctx, tenantID, subID); err == nil {
			code = s.Code
		}
		_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionSubscriptionItemUpdated, "subscription", subID, code, payload)
	}

	// subscription.pending_change.scheduled is queued in the change's
	// transaction (Service.SchedulePlanChange).

	respond.JSON(w, r, http.StatusOK, result)
}

// cancelPendingItemChange cancels the plan change scheduled on an item. The
// store queues subscription.pending_change.canceled in the clear's
// transaction. Idempotent: with no change scheduled, or one another cancel
// cleared first, it answers 200 with the unchanged item and records nothing.
// A change that already took effect answers 409.
func (h *Handler) cancelPendingItemChange(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	subID := chi.URLParam(r, "id")
	itemID := chi.URLParam(r, "itemID")

	item, canceled, err := h.svc.CancelPendingItemChange(r.Context(), tenantID, subID, itemID)
	if err != nil {
		respond.FromError(w, r, err, "subscription item")
		return
	}
	if !canceled {
		// Nothing was canceled, so the activity timeline gets no row. The
		// store queued no event either.
		audit.MarkSkip(r.Context())
		respond.JSON(w, r, http.StatusOK, item)
		return
	}

	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", subID, "", map[string]any{
			"action":  domain.SubAuditPendingPlanChangeCanceled,
			"item_id": item.ID,
		})
	}

	respond.JSON(w, r, http.StatusOK, item)
}

func planIDsFromItems(items []domain.SubscriptionItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.PlanID)
	}
	return out
}

// --- Activity timeline (T0-18) ---
//
// Industry-standard subscription detail view (Stripe, Lago, Orb) shows
// a chronological feed of everything that happened to a subscription so
// a CS rep responding to "why was my sub cancelled?" lands on the right
// page with the right story already written. We source it from the
// audit_log — every lifecycle mutation (create/pause/resume/cancel,
// plan changes) is already captured there with the
// actor, timestamp, and a metadata blob. No new instrumentation needed,
// and no RLS gap since audit.Logger.Query already runs under the
// tenant-scoped tx.

// TimelineEvent is the wire shape the SPA's timeline component consumes.
// Kept structurally compatible with the invoice payment-timeline event
// so the React renderer can handle both without branching logic.
type TimelineEvent struct {
	Timestamp   string `json:"timestamp"`
	Source      string `json:"source"`
	EventType   string `json:"event_type"`
	Status      string `json:"status"`
	Description string `json:"description"`
	// sortAt is the row's created_at at full precision, the ordering axis,
	// never serialized. The serialized Timestamp truncates to seconds, so
	// sorting it could invert a same-second pair.
	sortAt time.Time
	// Detail renders as a sub-line beneath the description (mirrors
	// invoice timeline's same-named field). Used for the
	// human-meaningful context that doesn't belong in the main line:
	// "At end of current period", "Amount ≥ …",
	// "Plan: … → …", "After next cycle close", etc.
	Detail string `json:"detail,omitempty"`
	// DetailTimestamp ships the RFC3339 timestamp that the detail
	// prefix refers to (e.g. "Auto-resumes" → resumes_at). When set,
	// the frontend formats it in tenant TZ via formatDateTime so the
	// sub-line stays consistent with the main row timestamp. Pre-fix
	// the backend formatted the timestamp inline in UTC, producing
	// rows that mixed the operator's TZ (main row) with UTC (sub-line)
	// — confusing on first read.
	DetailTimestamp string `json:"detail_timestamp,omitempty"`
	ActorType       string `json:"actor_type,omitempty"`
	ActorName       string `json:"actor_name,omitempty"`
	ActorID         string `json:"actor_id,omitempty"`
	// Error is the line's problem: what went wrong on a failure row, what it
	// means on a warning row.
	Error string `json:"error,omitempty"`
	// Line is the row as the activity line standard words it (ADR-128):
	// keyed by its audit row, with the actor from that row. Description,
	// Detail, DetailTimestamp, Error and Status above are filled from it
	// (fillFromLine), so a client that reads only the older fields shows the
	// same words.
	Line activity.Line `json:"line"`
}

// fillFromLine stamps the line's id, actor and time and copies its words
// into the older fields: the title is the description, the meta line
// without the actor is the detail (the card shows the actor from
// actor_name), the problem is the error and the tone is the status.
func (e *TimelineEvent) fillFromLine(id string, actor *activity.Actor) {
	e.Line.ID = id
	e.Line.Actor = actor
	e.Line = activity.Stamp(e.Line, e.sortAt)
	e.Description = e.Line.Title
	e.Detail, e.DetailTimestamp = legacyDetail(e.Line)
	e.Error = e.Line.Problem
	e.Status = legacyStatus(e.Line.Tone)
}

// planLabel renders an operator-facing plan reference: prefer the
// human-readable plan name from planNames, fall back to "Plan {id}"
// only when the lookup is empty (deleted plan, lookup failure, or
// the description is generated outside the timeline handler where
// the map isn't populated). Industry standard — Stripe / Lago /
// Chargebee / Orb all show plan names in activity feeds, never raw
// "plan_xxx" tokens.
func planLabel(planID string, planNames map[string]string) string {
	if name, ok := planNames[planID]; ok && name != "" {
		return name
	}
	return planID
}

// plural returns "s" for n != 1, else "". Tiny helper to avoid the
// "1 thresholds" / "2 threshold" pluralization mistake.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// InvoiceLabeler names an invoice a subscription activity row links to: a
// spend threshold's early invoice (ADR-128 rule 8). An error (the invoice no longer
// exists, or could not be read) leaves the row's invoice as plain text.
type InvoiceLabeler interface {
	InvoiceNumber(ctx context.Context, tenantID, invoiceID string) (string, error)
}

// SetInvoiceLabeler wires the invoice numbers the timeline's links show.
// Unset, rows name no invoice by link.
func (h *Handler) SetInvoiceLabeler(l InvoiceLabeler) { h.invoiceLabels = l }

// invoiceNumbers looks up the number of every invoice the entries name, once
// each. An invoice that cannot be read is left out, so its row links nothing.
func (h *Handler) invoiceNumbers(ctx context.Context, tenantID string, entries []domain.AuditEntry) map[string]string {
	out := map[string]string{}
	if h.invoiceLabels == nil {
		return out
	}
	tried := map[string]bool{}
	for _, e := range entries {
		id := metaString(e.Metadata, "invoice_id")
		if id == "" || tried[id] {
			continue
		}
		tried[id] = true
		if num, err := h.invoiceLabels.InvoiceNumber(ctx, tenantID, id); err == nil && num != "" {
			out[id] = num
		}
	}
	return out
}

func (h *Handler) activityTimeline(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	// Verify the subscription exists + belongs to this tenant before
	// leaking a 200 with empty events — otherwise a bad id returns the
	// same shape as a real sub that just has no audit yet.
	if _, err := h.svc.Get(r.Context(), tenantID, id); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "subscription")
			return
		}
		respond.InternalError(w, r)
		return
	}
	events := []TimelineEvent{}
	truncated := false

	if h.auditLogger != nil {
		// Pull a generous slice of audit entries for this sub — the UI
		// shows the most recent first anyway, and subs rarely have more
		// than a few dozen mutations over their lifetime. 100 is the
		// store's hard clamp (audit.Logger.Query). The offset path's total
		// count tells us whether the sub outgrew it; the response carries
		// an explicit `truncated` flag so >100-row histories can't
		// silently start mid-life (the DESC query keeps the NEWEST rows,
		// so it's the earliest events, the create first, that drop).
		//
		// The filter is deliberately pinned to this one subscription
		// (ResourceType+ResourceID): the timeline is an object-scoped
		// activity view under PermSubscriptionRead, NOT a general audit
		// reader — cross-resource querying stays behind the audit-log
		// route's stricter permission. TestActivityTimeline_* pin both
		// this scope and the error/truncation contracts.
		entries, total, err := h.auditLogger.Query(r.Context(), tenantID, audit.QueryFilter{
			ResourceType: "subscription",
			ResourceID:   id,
			Limit:        100,
		})
		if err == nil {
			truncated = total > len(entries)
			// Plan-name lookup so the timeline shows "Pro Monthly" instead
			// of "hc_pln_d83g2obmajdtlif0mk00". Collect every plan_id
			// referenced in metadata (plan_id, old_plan_id, new_plan_id)
			// across all entries, batch-fetch via the wired PlanReader,
			// hand the map to describeSubscriptionAction. Missing plans
			// (deleted, RLS gap, unwired reader) fall back to the raw
			// ID per planLabel's contract — operators still see
			// something rather than a blank.
			planNames := map[string]string{}
			if h.svc.plans != nil {
				wanted := map[string]struct{}{}
				for _, e := range entries {
					for _, key := range []string{"plan_id", "old_plan_id", "new_plan_id"} {
						if v, ok := e.Metadata[key].(string); ok && v != "" {
							wanted[v] = struct{}{}
						}
					}
					if arr, ok := e.Metadata["plan_ids"].([]any); ok {
						for _, v := range arr {
							if s, ok := v.(string); ok && s != "" {
								wanted[s] = struct{}{}
							}
						}
					}
				}
				for pid := range wanted {
					if p, err := h.svc.plans.GetPlan(r.Context(), tenantID, pid); err == nil {
						planNames[pid] = p.Name
					}
				}
			}
			labels := lineLabels{plans: planNames, invoices: h.invoiceNumbers(r.Context(), tenantID, entries)}
			for _, e := range entries {
				line := describeSubscriptionAction(e.Action, e.Metadata, labels)
				ev := TimelineEvent{
					Timestamp: e.CreatedAt.UTC().Format(time.RFC3339),
					Source:    "audit",
					EventType: e.Action,
					ActorType: e.ActorType,
					ActorName: e.ActorName,
					ActorID:   e.ActorID,
					sortAt:    e.CreatedAt,
					Line:      line,
				}
				ev.fillFromLine(e.ID, activity.ActorFromAudit(e.ActorType, e.ActorName))
				events = append(events, ev)
			}
		} else {
			// Audit rows are this endpoint's ONLY event source — an empty
			// 200 on query failure was indistinguishable from "no history",
			// on a surface whose purpose is forensic reconstruction. Fail
			// loud instead.
			slog.ErrorContext(r.Context(), "subscription timeline: audit query",
				"subscription_id", id, "error", err)
			respond.InternalError(w, r)
			return
		}
	}

	// Ascending order: CS reps read a timeline top-down, earliest first.
	// Rows at one instant keep write order: the audit query is newest
	// first, so the list is reversed before the stable sort.
	slices.Reverse(events)
	timeline.SortStable(events,
		func(e TimelineEvent) time.Time { return e.sortAt },
		func(a, b TimelineEvent) bool { return false })

	respond.JSON(w, r, http.StatusOK, map[string]any{
		"events": events,
		// True when the sub has more audit rows than the 100 fetched —
		// the timeline then starts mid-history (earliest events dropped).
		"truncated": truncated,
	})
}
