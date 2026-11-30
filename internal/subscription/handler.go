package subscription

import (
	"context"
	"errors"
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

// PlanMeterReader returns every meter a plan has ever had a price for.
// Service.rejectMeterOverlap compares them with the meters of the customer's
// other active subscriptions, so that two subscriptions never bill one meter
// (ADR-130). It takes every meter ever priced, not only today's prices, so
// the check errs toward refusing. *pricing.PostgresStore implements it,
// wired in wire.go.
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
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger configures audit logging for financial operations.
func (h *Handler) SetAuditLogger(l auditRecorder) { h.auditLogger = l }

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
	r.Post("/{id}/retry-billing", h.retryBilling)

	// A plan change takes effect at the end of the period.
	r.Post("/{id}/schedule-plan-change", h.schedulePlanChange)
	r.Delete("/{id}/scheduled-plan-change", h.cancelScheduledPlanChange)
	r.Get("/{id}/timeline", h.activityTimeline)
	return r
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	// Create reads the time from ctx. The router binds one time to each
	// request (bindRequestTime), so all of the create's writes share it.
	ctx := r.Context()
	sub, err := h.svc.Create(ctx, tenantID, input)
	if err != nil {
		// Answer 409 concurrent_change when the create lost a deadlock or a
		// lock wait, such as on the customer-rules lock
		// (postgres.LockCustomerRulesTx). The client may send it again (ADR-136):
		//   - nothing commits before the create's one transaction;
		//   - once that transaction commits, Create returns no error.
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription")
		return
	}

	// The create's audit row: its created_at is real time (when the operator
	// acted).
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionCreate, "subscription", sub.ID, sub.Code, map[string]any{
			"customer_id": sub.CustomerID,
			"plan_id":     sub.PlanID,
		})
	}

	// The store queued subscription.created in the create's transaction
	// (PostgresStore.CreateWithBill); the handler sends no event.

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
	// Refuse an unknown ?status= with a 422, as for ?billing=. It would match
	// no row and read as "there are none of those".
	status := r.URL.Query().Get("status")
	switch domain.SubscriptionStatus(status) {
	case "", domain.SubscriptionActive, domain.SubscriptionCanceled:
	default:
		respond.ValidationField(w, r, "status", "status must be one of active, canceled")
		return
	}

	// Refuse a ?sort or ?dir that subscriptionSort does not allow, with a 422
	// that names the allowed values, so the client knows its order was not
	// applied.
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

	sub, err := h.svc.Cancel(r.Context(), tenantID, id)
	if err != nil {
		// Answer 409 concurrent_change when the cancel returned ErrPeriodMoved
		// or lost a deadlock or a lock wait. The client may send it again.
		//
		// ErrPeriodMoved means nothing was written: the subscription changed
		// on both attempts while the final bill was priced, or its period now
		// starts after the request's instant (ADR-139). Only this handler
		// turns it into a 409: dunning, which cancels through the service,
		// still gets ErrPeriodMoved.
		//
		// Sending again is safe because the only thing either case commits
		// first is an ended period's invoice. The period close bills a period
		// at most once, by a compare-and-set on the period (ADR-136).
		if errors.Is(err, ErrPeriodMoved) {
			err = respond.ConcurrentChange()
		}
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription")
		return
	}

	// Service.Cancel wrote the audit row and queued subscription.canceled in
	// the cancel's transaction (ADR-090), so a cancel by dunning is recorded
	// the same way; the handler writes neither.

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
		// Record when the cancel takes effect, for the activity line to show.
		if sub.CancelEffectiveAt != nil {
			meta["cancel_effective_at"] = sub.CancelEffectiveAt.UTC()
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, meta)
	}

	// The store queued subscription.cancel_scheduled in the schedule's
	// transaction (PostgresStore.ScheduleCancellation); the handler sends no
	// event.

	h.respondSub(w, r, http.StatusOK, sub)
}

// retryBilling bills now a subscription whose billing is failing or parked
// (parked: the billing run has stopped retrying it) (ADR-119). The service
// clears the saved failure and writes its audit row in one transaction, then
// bills. The handler writes no audit row.
//
// A 200 carries the subscription, invoices_generated and still_due. The
// outcome is one of:
//   - billed, or nothing was left to bill: no billing_failure, still_due is
//     false;
//   - failed again, and the failure was saved: billing_failure is set;
//   - the attempt did not complete and nothing was saved: no
//     billing_failure, still_due is true, and the next billing run attempts
//     it.
//
// A 409 billing_not_failing means there is nothing to retry.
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

	// The store queued subscription.cancel_cleared in the clear's transaction
	// (PostgresStore.ClearScheduledCancellation); the handler sends no event.

	h.respondSub(w, r, http.StatusOK, sub)
}

// schedulePlanChange schedules a plan change for the end of the current
// period. The body takes plan_id only; any other field is refused, naming
// it. The close of the period applies the change, after it bills the ended
// period on the current plan. The answer is the subscription, with the
// change in pending_plan_id and pending_plan_effective_at.
func (h *Handler) schedulePlanChange(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	subID := chi.URLParam(r, "id")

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

	sub, err := h.svc.SchedulePlanChange(ctx, tenantID, subID, input)
	if err != nil {
		// Answer 409 concurrent_change when the change lost a deadlock or a
		// lock wait. The client may send it again (ADR-136):
		//   - the only thing committed before it is CloseEndedPeriodFirst's
		//     invoice, and the period close bills a period at most once, by a
		//     compare-and-set on the period;
		//   - once the change's transaction commits, it returns no error.
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "subscription")
		return
	}

	if h.auditLogger != nil {
		payload := map[string]any{
			"action": domain.SubAuditPlanChangeScheduled,
			// The subscription keeps its plan until the change takes effect.
			"old_plan_id": sub.PlanID,
			"new_plan_id": sub.PendingPlanID,
		}
		// The boundary the change lands on.
		if sub.PendingPlanEffectiveAt != nil {
			payload["effective_at"] = sub.PendingPlanEffectiveAt.UTC()
		}
		_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionSubscriptionPlanChange, "subscription", sub.ID, sub.Code, payload)
	}

	// Service.SchedulePlanChange queued subscription.pending_change.scheduled
	// in the change's transaction; the handler sends no event.

	h.respondSub(w, r, http.StatusOK, sub)
}

// cancelScheduledPlanChange cancels the scheduled plan change. The store
// queues subscription.pending_change.canceled in the clear's transaction.
// It is idempotent. When no change is scheduled, or another request already
// canceled it, it answers 200 with the unchanged subscription and records
// nothing. A change that already took effect answers 409.
func (h *Handler) cancelScheduledPlanChange(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	subID := chi.URLParam(r, "id")

	sub, canceled, err := h.svc.CancelPendingPlanChange(r.Context(), tenantID, subID)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}
	if !canceled {
		// Nothing was canceled, so the activity timeline gets no row. The
		// store queued no event either.
		audit.MarkSkip(r.Context())
		h.respondSub(w, r, http.StatusOK, sub)
		return
	}

	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, map[string]any{
			"action": domain.SubAuditPendingPlanChangeCanceled,
		})
	}

	h.respondSub(w, r, http.StatusOK, sub)
}

// --- Activity timeline ---
//
// GET /{id}/timeline lists everything that happened to one subscription,
// earliest first, so a support person can answer "why was this canceled?".
// It reads the subscription's audit_log rows: every lifecycle change
// (create, cancel, plan changes) is already recorded there, with its actor,
// time and metadata. audit.Logger.Query reads them in a tenant-scoped
// transaction, so row-level security applies.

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
	// prefix refers to (e.g. "On" → the cancel's date). When set,
	// the frontend formats it in tenant TZ via formatDateTime so the
	// sub-line stays consistent with the main row timestamp. Pre-fix
	// the backend formatted the timestamp inline in UTC, producing
	// rows that mixed the operator's TZ (main row) with UTC (sub-line)
	// — confusing on first read.
	DetailTimestamp string `json:"detail_timestamp,omitempty"`
	ActorType       string `json:"actor_type,omitempty"`
	ActorName       string `json:"actor_name,omitempty"`
	ActorID         string `json:"actor_id,omitempty"`
	// Error is the activity line's Problem: what went wrong on a failure
	// row, what it means on a warning row.
	Error string `json:"error,omitempty"`
	// Line is the row's activity line: the title, problem, meta line and
	// tone the backend words for it (ADR-128). Its id is the audit row's, and
	// its actor comes from that row. fillFromLine fills Description, Detail,
	// DetailTimestamp, Error and Status from it, so a client that reads only
	// those older fields shows the same words.
	Line activity.Line `json:"line"`
}

// fillFromLine sets the line's id, actor and time, then copies its words
// into the older fields:
//   - Title into Description;
//   - Detail, the meta line before the actor, into Detail and
//     DetailTimestamp (legacyDetail). The dashboard shows the actor from
//     actor_name;
//   - Problem into Error;
//   - Tone into Status (legacyStatus).
func (e *TimelineEvent) fillFromLine(id string, actor *activity.Actor) {
	e.Line.ID = id
	e.Line.Actor = actor
	e.Line = activity.Stamp(e.Line, e.sortAt)
	e.Description = e.Line.Title
	e.Detail, e.DetailTimestamp = legacyDetail(e.Line)
	e.Error = e.Line.Problem
	e.Status = legacyStatus(e.Line.Tone)
}

// planLabel returns the plan's name from planNames, so a timeline row shows
// "Pro Monthly" rather than a plan id. It returns planID itself when the map
// has no name for it: a deleted plan, a failed read, or a caller that built
// no map.
func planLabel(planID string, planNames map[string]string) string {
	if name, ok := planNames[planID]; ok && name != "" {
		return name
	}
	return planID
}

// plural returns "s" for n != 1, else "", so a count reads "1 day" and
// "2 days".
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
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
		// Read the newest 100 audit rows of this subscription. A subscription
		// rarely has more than a few dozen. Query also returns the total
		// count, so truncated is set when there are more. The query is newest
		// first, so a longer history loses its earliest rows, the create
		// first, and the response says so.
		//
		// The filter is pinned to this one subscription (ResourceType and
		// ResourceID). The timeline is a view of one subscription under
		// PermSubscriptionRead, not a general audit reader. Reading across
		// resources stays behind the audit-log route's stricter permission.
		// The TestActivityTimeline_ tests pin this scope and the error and
		// truncation behavior.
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
			labels := lineLabels{plans: planNames}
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
			// Answer 500 when the audit query fails. Audit rows are the
			// timeline's only source, so an empty 200 would look like a
			// subscription with no history.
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
