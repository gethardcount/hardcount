package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

var slugPattern = regexp.MustCompile(`^[a-zA-Z0-9_\-]+$`)

// SettingsReader is the narrow surface this service uses to resolve
// the tenant's timezone for period-boundary snapping. Optional —
// nil-safe, falls back to UTC. Avoids importing internal/tenant
// directly so the dependency graph stays acyclic.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// CustomerReader fetches a customer by id on a tenant- and mode-scoped
// transaction: the narrow shape Create uses to confirm the customer is the
// caller's and not archived. Implemented by *customer.PostgresStore.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

// BillWriter writes, on the caller's transaction, a bill planned before that
// transaction opened (ADR-139). locked is the row the transaction's
// compare-and-set returned. inv is empty when there is nothing to bill.
// ErrWatermarkMoved means something the plan read changed before the
// transaction, and nothing was written: the caller rolls back and plans
// again. Any other error rolls the change back. After commit the caller runs
// afterCommit (never nil on success: it counts usage the invoice left
// unpriced, which a rolled-back, retried change must not count twice), then
// FinishRelief, then FinalizeOnCreateInvoice.
type BillWriter func(ctx context.Context, tx *sql.Tx, locked domain.Subscription) (inv domain.Invoice, r domain.Relief, afterCommit func(), err error)

// Biller is the narrow shape used after Create + Cancel to handle
// the in_advance bill_timing artifacts (ADR-031): day-1 invoice on
// create, cancel proration credit on mid-period cancel. Optional —
// nil-safe; without it, in_advance subs silently behave like
// in_arrears (no day-1 invoice, no cancel proration). Implemented
// by *billing.Engine.
type Biller interface {
	// PlanCancelBill prices a cancel's final invoice and plans its relief
	// (ADR-056, ADR-118), with no transaction open: sub is the row the
	// cancel read, priced as canceled at at. The tax call (a network call
	// for a Stripe Tax tenant) runs here, so no lock waits on it. The writer
	// it returns writes the relief (credit-note drafts, issue_pending, for
	// paid and partly-used unpaid funding invoices, and an in-place void of
	// a fully-unused unpaid one) and then numbers and inserts the final
	// invoice, so the relief's credit-note locks come before the tenant's
	// number row, the order every credit-note writer keeps. It refuses
	// (InvalidState, code unbilled_period) a cancel at or after
	// current_period_end: that period ended unbilled, and no billing run
	// bills a canceled subscription. An error names the step that failed
	// (the final invoice or the relief).
	PlanCancelBill(ctx context.Context, sub domain.Subscription, at time.Time) (BillWriter, error)
	// FinishRelief runs a committed relief's post-commit legs (issue the
	// drafts; the voids' tax reversal). Each leg is durable and recovered by
	// its own sweep. Each void's invoice.voided committed with the relief. It
	// returns an error when an Issue call returned one and the note is not
	// issued: that note has reduced nothing yet.
	FinishRelief(ctx context.Context, sub domain.Subscription, r domain.Relief) error
	// BillOnCreateTx is the in-tx variant of BillOnCreate: it inserts the day-1
	// in_advance invoice on the caller's tx (no finalize). ok=false means there
	// was nothing to bill (no in_advance items / zero subtotal) or an idempotent
	// skip. Used by create. startAt is the instant the billed period began
	// (the request's now); the pause is read as it stood then.
	BillOnCreateTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription, startAt time.Time) (domain.Invoice, bool, error)
	// FinalizeOnCreateInvoice runs the post-commit external steps (tax
	// commit, auto-charge) for an invoice inserted via BillOnCreateTx or a
	// cancel's writer. Called AFTER the tx commits — never inside it. The
	// invoice's audit row and invoice.finalized committed with the insert.
	FinalizeOnCreateInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice)
}

// DueBiller bills one subscription now, through the same attempt the billing
// run makes (period CAS, failure record and all). It is the bill half of the
// operator's retry-billing action (ADR-119) and of the close every
// subscription write runs first (closeEndedPeriods). Its own one-method
// interface, not a method on Biller, so the fakes of that interface do not
// all grow. Implemented by *billing.Engine.
//
// grace is the invoice grace the attempt honours (ADR-120): a due instant
// counts only once grace has passed after it. 0 closes every ended period
// now, as the operator's writes do; dunning's final pause and cancel pass
// INVOICE_GRACE_PERIOD, so a catch-up closes the periods past their grace and
// leaves the newest to its grace.
type DueBiller interface {
	BillDue(ctx context.Context, tenantID, subscriptionID string, grace time.Duration) (invoicesGenerated int, err error)
}

type Service struct {
	store Store
	// clock is the server's clock: the router's clk, the one the engine
	// bills by. Who binds a subscription action's time:
	//   - a request, the API (api.bindRequestTime), with one read of the
	//     server's clock;
	//   - the billing run and this service's job (pause resume), each
	//     subscription its own instant;
	//   - dunning's final action (a pause or a cancel), its run's time.
	// Each entry point keeps that time. Without one, two reads of the time in
	// one action could differ, and a store's stamp could fall on another time
	// than the action's.
	clock     clock.Clock
	settings  SettingsReader
	customers CustomerReader
	profiles  ProfileCurrencyReader
	plans     PlanReader
	// planMeters reads each plan's meters for the overlap guard
	// (rejectMeterOverlap). Unwired (narrow unit tests), the guard is off.
	planMeters PlanMeterReader
	biller     Biller
	dueBiller  DueBiller
	// invoiceGrace is INVOICE_GRACE_PERIOD (ADR-120). Only dunning's final
	// pause and cancel wait for it; see SetInvoiceGrace.
	invoiceGrace time.Duration
	// No event dispatcher: the service sends no webhook itself. A writer's
	// events are queued in its transaction by the store
	// (PostgresStore.SetOutboxEnqueuer); the operator's own are sent by
	// the handler.
	audit AuditLogger
}

// AuditLogger is the narrow audit-write interface the service uses to
// record state-changing operations that are reachable from multiple
// callers (operator-driven via Handler + system-driven via the dunning
// adapter, etc). Pre-fix the audit-write lived only in Handler — which
// meant dunning's auto-pause path bypassed it entirely, leaving the
// Activity timeline blank for any sub paused by exhausted dunning.
// Matches *audit.Logger so SetAuditLogger(auditLogger) wires it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	// LogInTx is the ADR-090 in-tx emission: the audit row rides the
	// caller's transaction (Cancel uses it inside CancelAtomicWithBill so
	// the cancel flip, the final invoice, and the audit row share fate).
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger wires the audit logger used by state-changing service
// methods (PauseCollection / ResumeCollection today). Optional — without
// it those methods skip the audit write (test-friendly).
func (s *Service) SetAuditLogger(l AuditLogger) {
	s.audit = l
}

func NewService(store Store, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.Real()
	}
	return &Service{store: store, clock: clk}
}

// SetSettingsReader wires the tenant settings reader. Kept as a setter
// rather than a constructor arg because wire.go builds the settings
// store after the subscription service today; setter avoids a forced
// re-order. Calls before the setter is wired fall back to UTC for
// period snapping (tested via the nil branch of tenantLocation).
func (s *Service) SetSettingsReader(r SettingsReader) {
	s.settings = r
}

// SetCustomerReader wires the customer fetcher used at sub-create time
// to refuse a customer outside the caller's tenant and mode, or archived.
// When unwired (narrow unit tests), neither check runs. Production wires
// the real customer store via wire.go.
func (s *Service) SetCustomerReader(r CustomerReader) {
	s.customers = r
}

// ProfileCurrencyReader is the narrow seam for the ADR-100 currency pin:
// the customer's billing-profile currency is the highest-precedence invoice
// label, so a new plan must match it. Nil-safe like every sibling guard
// seam; production wires the customer store via wire.go.
type ProfileCurrencyReader interface {
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

func (s *Service) SetProfileReader(r ProfileCurrencyReader) {
	s.profiles = r
}

// SetPlanReader wires the plan fetcher used to read BillingInterval
// at Create for yearly-aware period anchoring. Optional —
// nil-safe; without it, the period helpers default to monthly math
// (pre-Bug-#10 behavior). Production wires the pricing store via
// wire.go.
func (s *Service) SetPlanReader(r PlanReader) {
	s.plans = r
}

// SetPlanMeterReader wires the plan meter read the overlap guard uses.
func (s *Service) SetPlanMeterReader(r PlanMeterReader) {
	s.planMeters = r
}

// SetBiller wires the billing engine for the in_advance first-invoice
// path (ADR-031). Optional — without it, in_advance plans silently
// behave like in_arrears until the next cycle close. Production wires
// *billing.Engine via wire.go; unit tests can leave it unwired
// because most don't exercise the day-1 invoice path.
func (s *Service) SetBiller(b Biller) {
	s.biller = b
}

// SetDueBiller wires the engine for RetryBilling and for Cancel's bill of an
// ended period. Without it a retry still clears the failure record, and the
// next billing run bills the subscription; a cancel after the period end is
// refused until that run has billed the period.
func (s *Service) SetDueBiller(b DueBiller) {
	s.dueBiller = b
}

// SetInvoiceGrace sets INVOICE_GRACE_PERIOD (ADR-120), the same value the
// billing engine's runs wait for (billing.Engine.SetInvoiceGrace). Dunning's
// final pause and cancel (PauseCollectionForDunning, CancelForDunning) do not
// close a period that ended less than this long ago: dunning is not the
// operator acting now, so it waits for the grace like the billing run, and
// usage that arrives inside the grace is on the period's invoice. Every other
// subscription write closes the ended period at once. Unset (0) waits for
// nothing.
func (s *Service) SetInvoiceGrace(d time.Duration) {
	s.invoiceGrace = d
}

// InsideInvoiceGraceError is the answer of a dunning final action (pause or
// cancel) that would close a period still inside its invoice grace. Nothing
// was billed or changed. Until is when the grace ends (the due instant plus
// INVOICE_GRACE_PERIOD, truncated to the microsecond the database keeps): the
// action can run then.
type InsideInvoiceGraceError struct {
	Until time.Time
}

func (e *InsideInvoiceGraceError) Error() string {
	return "the subscription's ended period is inside its invoice grace until " + e.Until.UTC().Format(time.RFC3339Nano)
}

// tenantLocation resolves the tenant's billing timezone (ADR-077). The zone
// sets the stored period boundaries and anchor day every later close bills
// from, so a settings read failure or an unloadable zone is an error, never
// UTC: a guessed zone would store a boundary hours off the tenant's civil day
// (P24, same rule as billing.Engine.tenantLocation). UTC only when the setting
// is unset.
func (s *Service) tenantLocation(ctx context.Context, tenantID string) (*time.Location, error) {
	if s.settings == nil {
		return time.UTC, nil // test seam; production always wires settings
	}
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant timezone: %w", err)
	}
	if ts.Timezone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(ts.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load tenant timezone %q: %w", ts.Timezone, err)
	}
	return loc, nil
}

// firstPeriodFromStart computes the first billing period of a sub created
// at `at`.
//
// Yearly billing: always anniversary semantics — period begins at `at`
// (day-snapped) and ends at `at + 1 year`. Stripe doesn't ship calendar
// yearly either; a "stub to next Jan 1" model has no industry analog.
//
// Monthly + calendar: stub from `at` to the next calendar-month
// boundary (proration handled by billOnePeriod).
//
// Monthly + anniversary: full month from `at`.
func firstPeriodFromStart(at time.Time, billingTime domain.SubscriptionBillingTime, interval domain.BillingInterval, loc *time.Location) (time.Time, time.Time, int) {
	ps := domain.BeginningOfDayIn(at, loc)
	anchorDay := domain.AnchorDayFor(ps, billingTime, interval, loc)
	pe := domain.NextBillingPeriodEnd(ps, billingTime, interval, loc, anchorDay)
	return ps, pe, anchorDay
}

// rejectMixedItemIntervals validates that every item's plan shares
// the same BillingInterval AND the same BaseBillTiming. Returns
// errs.Invalid("items", ...) on mismatch.
//
//   - Interval mix: Stripe / Lago / Chargebee all reject mixed
//     intervals on a single sub because the period anchor is per-sub
//     and a monthly + yearly mix has no coherent cycle.
//   - Bill-timing mix: in_arrears and in_advance carry different
//     invoice-shape semantics (close elapsed vs open upcoming) and
//     mixing them on the same sub would emit inconsistent lines on the
//     same invoice. Hardcount's hybrid invoice shape assumes a uniform
//     bill_timing across items.
//
// Empty BillingInterval defaults to monthly; empty BaseBillTiming
// defaults to in_arrears — matching the engine's lenient defaults so
// pre-ADR-031 plans validate cleanly.
//
// Plan-fetch errors (RLS gap / deleted plan) surface as
// errs.Invalid so the operator gets a clean 400 instead of a 500.
func (s *Service) rejectMixedItemIntervals(ctx context.Context, tenantID string, items []domain.SubscriptionItem) error {
	if len(items) < 2 {
		return nil
	}
	first, err := s.plans.GetPlan(ctx, tenantID, items[0].PlanID)
	if err != nil {
		return errs.Invalid("items", fmt.Sprintf("plan %q not found", items[0].PlanID))
	}
	firstInterval := first.BillingInterval
	if firstInterval == "" {
		firstInterval = domain.BillingMonthly
	}
	firstTiming := first.BaseBillTiming
	if firstTiming == "" {
		firstTiming = domain.BillInArrears
	}
	for _, it := range items[1:] {
		plan, err := s.plans.GetPlan(ctx, tenantID, it.PlanID)
		if err != nil {
			return errs.Invalid("items", fmt.Sprintf("plan %q not found", it.PlanID))
		}
		otherInterval := plan.BillingInterval
		if otherInterval == "" {
			otherInterval = domain.BillingMonthly
		}
		if otherInterval != firstInterval {
			return errs.Invalid("items", fmt.Sprintf(
				"all items must share the same billing interval (plan %q is %s, plan %q is %s)",
				items[0].PlanID, firstInterval, it.PlanID, otherInterval))
		}
		otherTiming := plan.BaseBillTiming
		if otherTiming == "" {
			otherTiming = domain.BillInArrears
		}
		if otherTiming != firstTiming {
			return errs.Invalid("items", fmt.Sprintf(
				"all items must share the same bill_timing (plan %q is %s, plan %q is %s)",
				items[0].PlanID, firstTiming, it.PlanID, otherTiming))
		}
	}
	return nil
}

// rejectArchivedPlans refuses plans that are archived, for Create, the write
// that puts new business on a plan (ADR-067). An archived plan keeps billing
// the items already on it (archive is not cancel); it only takes no new ones.
// A plan change keeps its own check on the plan it has already read
// (checkPlanChange). Callers check s.plans != nil.
func (s *Service) rejectArchivedPlans(ctx context.Context, tenantID string, planIDs []string) error {
	for _, pid := range planIDs {
		plan, err := s.plans.GetPlan(ctx, tenantID, pid)
		if err != nil {
			return errs.Invalid("items", fmt.Sprintf("plan %q not found", pid))
		}
		if plan.Status == domain.PlanArchived {
			return errs.InvalidState(fmt.Sprintf("plan %q is archived — unarchive it or pick an active plan", pid))
		}
	}
	return nil
}

// guardPlanChangeCurrency assembles the currency-pin inputs for a plan
// change: the incoming plan, the sub's OTHER items' plans, and the outgoing
// plan of the changed item, which is the currency the subscription bills in
// until the change applies, so a single-item sub cannot change currency at
// the boundary either.
func (s *Service) guardPlanChangeCurrency(ctx context.Context, tenantID string, sub domain.Subscription, subscriptionID, itemID, newPlanID string) error {
	pin := []string{newPlanID}
	outgoing := ""
	for _, it := range sub.Items {
		if it.ID == itemID {
			outgoing = it.PlanID
			continue
		}
		pin = append(pin, it.PlanID)
	}
	return s.rejectCurrencyMismatch(ctx, tenantID, sub.CustomerID, subscriptionID, pin, outgoing)
}

// rejectCurrencyMismatch is the ADR-100 customer currency pin, enforced at
// every write that binds a plan to a subscription (create, plan change).
// The invoice engine attaches rule-computed cents to ONE currency
// label without conversion, so every currency source in a customer's billing
// must agree: the candidate plans among themselves, the outgoing plan on a
// plan change (the subscription's currency until it applies), the customer's
// billing-profile currency (highest-precedence invoice label, so a mismatch
// relabels plan prices), and the customer's other non-terminal subs (a
// customer is billed in one currency; manual invoices take it too, and a
// credit pays only invoices in its own currency, ADR-129). Skipped when
// PlanReader isn't wired (narrow unit tests), mirroring every sibling guard.
func (s *Service) rejectCurrencyMismatch(ctx context.Context, tenantID, customerID, excludeSubID string, planIDs []string, outgoingPlanID string) error {
	if s.plans == nil {
		return nil
	}
	target, describe := "", ""
	if outgoingPlanID != "" {
		// A read error must not drop the outgoing currency from the pin.
		op, err := s.plans.GetPlan(ctx, tenantID, outgoingPlanID)
		if err != nil {
			return fmt.Errorf("currency pin: outgoing plan %q: %w", outgoingPlanID, err)
		}
		target = strings.ToUpper(strings.TrimSpace(op.Currency))
		describe = fmt.Sprintf("the item's current plan %q (%s)", op.Code, target)
	}
	for _, pid := range planIDs {
		plan, err := s.plans.GetPlan(ctx, tenantID, pid)
		if err != nil {
			return errs.Invalid("items", fmt.Sprintf("plan %q not found", pid))
		}
		cur := strings.ToUpper(strings.TrimSpace(plan.Currency))
		if cur == "" {
			continue
		}
		if target == "" {
			target, describe = cur, fmt.Sprintf("plan %q (%s)", plan.Code, cur)
			continue
		}
		if cur != target {
			return errs.InvalidState(fmt.Sprintf(
				"plan %q is in %s but %s is in %s — a subscription bills in one currency; pick same-currency plans or use a separate customer",
				plan.Code, cur, describe, target))
		}
	}
	if target == "" {
		return nil
	}
	if s.profiles != nil {
		bp, err := s.profiles.GetBillingProfile(ctx, tenantID, customerID)
		switch {
		case errors.Is(err, errs.ErrNotFound):
			// No billing profile: no profile currency to agree with.
		case err != nil:
			return fmt.Errorf("currency pin: billing profile: %w", err)
		default:
			pc := strings.ToUpper(strings.TrimSpace(bp.Currency))
			if pc != "" && pc != target {
				return errs.InvalidState(fmt.Sprintf(
					"the customer's billing profile is set to %s but this plan bills in %s — invoices would relabel amounts without conversion; change the profile currency or pick a %s plan",
					pc, target, pc))
			}
		}
	}
	others, err := s.store.CustomerSubPlanCurrencies(ctx, tenantID, customerID, excludeSubID)
	if err != nil {
		return fmt.Errorf("currency pin: customer subs: %w", err)
	}
	for _, o := range others {
		oc := strings.ToUpper(strings.TrimSpace(o.Currency))
		if oc != "" && oc != target {
			return errs.InvalidState(fmt.Sprintf(
				"this customer already has subscription %q billing in %s — a customer's subscriptions share one currency; use a %s plan or a separate customer",
				o.SubCode, oc, oc))
		}
	}
	return nil
}

// rejectMeterOverlap is the double-billing guard: no two live (active)
// subscriptions of a customer may bill the same meter,
// and no two items on one subscription may either. Usage aggregation is
// customer+meter scoped with NO subscription filter (engine.go
// AggregateForBillingPeriodByAgg), so overlapping meter sets would invoice
// the same usage once per subscription — silent double-billing. Migration
// 0026 dropped the one-live-sub-per-customer index deferring to
// "application policy"; this is that policy, scoped to the actual money
// invariant (disjoint-meter subs stay allowed).
//
// planIDs is the incoming plan set (all items on Create; the new plan on a
// plan change). currentSubID is the sub being changed ("" on Create — it
// doesn't exist yet) and only steers the error message: a same-sub conflict
// means "this sub already has an item on that meter". excludeItemID skips
// the item whose plan changes so its outgoing plan's meters don't
// self-conflict ("" for creates). Skipped when PlanReader isn't wired
// (narrow unit tests) — mirrors every sibling guard.
func (s *Service) rejectMeterOverlap(ctx context.Context, tenantID, customerID, currentSubID, excludeItemID string, planIDs []string) error {
	if s.plans == nil || s.planMeters == nil {
		return nil
	}
	meterPlan := make(map[string]string) // meter id → first candidate plan billing it
	meters := make([]string, 0, len(planIDs))
	for _, pid := range planIDs {
		if _, err := s.plans.GetPlan(ctx, tenantID, pid); err != nil {
			return errs.Invalid("items", fmt.Sprintf("plan %q not found", pid))
		}
		planMeters, err := s.planMeters.PlanMeterIDs(ctx, tenantID, pid)
		if err != nil {
			return fmt.Errorf("read the meters of plan %s: %w", pid, err)
		}
		for _, m := range planMeters {
			if prev, dup := meterPlan[m]; dup {
				if prev == pid {
					continue // same plan listing a meter twice — harmless
				}
				return errs.Invalid("items", fmt.Sprintf(
					"plans %q and %q both bill meter %s — usage would be invoiced twice; keep one of them", prev, pid, m))
			}
			meterPlan[m] = pid
			meters = append(meters, m)
		}
	}
	if len(meters) == 0 {
		return nil
	}
	conflicts, err := s.store.FindMeterConflicts(ctx, tenantID, customerID, excludeItemID, meters)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	c := conflicts[0]
	if c.SubscriptionID == currentSubID {
		return errs.InvalidState(fmt.Sprintf(
			"this subscription already has an item billing meter %s — usage would be invoiced twice; pick a plan that does not bill it",
			c.MeterID))
	}
	return errs.InvalidState(fmt.Sprintf(
		"subscription %q already bills meter %s for this customer — usage would be invoiced twice; cancel that subscription first, or price both plans as items on one subscription",
		c.SubscriptionCode, c.MeterID))
}

// firstPlanInterval returns the BillingInterval to use for period
// anchoring on a sub: the first item's plan's, read via PlanReader. A plan
// that cannot be read, or has no interval, is an error, and the caller stops
// before it writes anything (#1449). It used to anchor the period as monthly,
// so a yearly plan got a one-month first period, billed as a month, after a
// database blip. Without a PlanReader (narrow unit tests; production always
// wires the pricing store) and without items, the anchor is monthly.
//
// Stripe / Lago reject mixed intervals on the same sub. Hardcount should
// too eventually; for now the first-item-wins approach is consistent
// with how plans / currencies are resolved elsewhere (engine.go's
// firstPlanCurrency pattern).
func (s *Service) firstPlanInterval(ctx context.Context, tenantID string, items []domain.SubscriptionItem) (domain.BillingInterval, error) {
	if s.plans == nil || len(items) == 0 {
		return domain.BillingMonthly, nil
	}
	plan, err := s.plans.GetPlan(ctx, tenantID, items[0].PlanID)
	if errors.Is(err, errs.ErrNotFound) {
		// An item's plan cannot be deleted (ON DELETE RESTRICT), so a
		// missing one is a fault on this side: a 500, not a 404 that would
		// name the subscription.
		return "", fmt.Errorf("plan %s of the subscription's first item could not be found", items[0].PlanID)
	}
	if err != nil {
		return "", fmt.Errorf("read plan %s for the billing period: %w", items[0].PlanID, err)
	}
	if plan.BillingInterval == "" {
		return "", fmt.Errorf("plan %s has no billing interval", items[0].PlanID)
	}
	return plan.BillingInterval, nil
}

// CreateItemInput is a single priced line the caller wants on a new
// subscription. At least one item is required; duplicate plan_ids are rejected
// so the underlying UNIQUE (subscription_id, plan_id) never surfaces as a
// mid-transaction conflict.
type CreateItemInput struct {
	PlanID   string `json:"plan_id"`
	Quantity int64  `json:"quantity,omitempty"`
}

type CreateInput struct {
	Code        string                         `json:"code"`
	DisplayName string                         `json:"display_name"`
	CustomerID  string                         `json:"customer_id"`
	Items       []CreateItemInput              `json:"items"`
	BillingTime domain.SubscriptionBillingTime `json:"billing_time"`
}

// Create creates a subscription that starts now and bills its first
// in-advance period. Its caller
// binds the time first (the API does, for the create route), and
// Create reads every instant from ctx, so all its writes share one.
func (s *Service) Create(ctx context.Context, tenantID string, input CreateInput) (domain.Subscription, error) {
	code := strings.TrimSpace(input.Code)
	displayName := strings.TrimSpace(input.DisplayName)

	if code == "" {
		return domain.Subscription{}, errs.Required("code")
	}
	if !slugPattern.MatchString(code) {
		return domain.Subscription{}, errs.Invalid("code", "must contain only alphanumeric characters, hyphens, and underscores")
	}
	if displayName == "" {
		return domain.Subscription{}, errs.Required("display_name")
	}
	if input.CustomerID == "" {
		return domain.Subscription{}, errs.Required("customer_id")
	}
	if len(input.Items) == 0 {
		return domain.Subscription{}, errs.Required("items")
	}

	seen := make(map[string]struct{}, len(input.Items))
	items := make([]domain.SubscriptionItem, 0, len(input.Items))
	for i, in := range input.Items {
		if in.PlanID == "" {
			return domain.Subscription{}, errs.Required(fmt.Sprintf("items[%d].plan_id", i))
		}
		if _, dup := seen[in.PlanID]; dup {
			return domain.Subscription{}, errs.Invalid("items", fmt.Sprintf("duplicate plan_id %q", in.PlanID))
		}
		seen[in.PlanID] = struct{}{}
		qty := in.Quantity
		if qty == 0 {
			qty = 1
		}
		if qty < 1 {
			return domain.Subscription{}, errs.Invalid(fmt.Sprintf("items[%d].quantity", i), "must be >= 1")
		}
		items = append(items, domain.SubscriptionItem{
			PlanID:   in.PlanID,
			Quantity: qty,
		})
	}

	billingTime := input.BillingTime
	if billingTime == "" {
		billingTime = domain.BillingTimeCalendar
	}
	if billingTime != domain.BillingTimeCalendar && billingTime != domain.BillingTimeAnniversary {
		return domain.Subscription{}, errs.Invalid("billing_time", "must be calendar or anniversary")
	}
	// Reject mixed billing intervals across items (Stripe / Lago parity).
	// All items on a sub must share an interval — the period anchor is
	// per-sub, so a monthly + yearly mix has no coherent cycle. Skipped
	// when PlanReader isn't wired (narrow unit tests) or when there's
	// only one item.
	if s.plans != nil && len(items) > 1 {
		if err := s.rejectMixedItemIntervals(ctx, tenantID, items); err != nil {
			return domain.Subscription{}, err
		}
	}

	// Skipped when the customer reader isn't wired (narrow unit-test path).
	if s.customers != nil {
		cust, err := s.customers.Get(ctx, tenantID, input.CustomerID)
		if errors.Is(err, errs.ErrNotFound) {
			// This read runs in the caller's tenant and mode and is the only
			// check that does. The foreign key on customer_id is on the id
			// alone and foreign-key checks do not apply row-level security,
			// so the insert accepts another tenant's or the other mode's
			// customer.
			return domain.Subscription{}, errs.NotFound("customer")
		}
		if err != nil {
			// A read error must not skip the archived guard.
			return domain.Subscription{}, fmt.Errorf("get customer: %w", err)
		}
		// Archived customer = no NEW subscriptions (ADR-067). Archive's
		// contract is "hide + stop new business"; without this guard a
		// direct API call quietly starts billing a customer the operator
		// explicitly retired.
		if cust.Status == domain.CustomerStatusArchived {
			return domain.Subscription{}, errs.InvalidState("customer is archived — unarchive the customer before creating a subscription")
		}
	}

	planIDs := make([]string, 0, len(items))
	for _, it := range items {
		planIDs = append(planIDs, it.PlanID)
	}
	// Archived plans accept no new subscriptions (ADR-067; same enforcement
	// seam as the archived-customer guard). Pre-fix an archived plan
	// remained fully subscribable via the API — archive only hid it from
	// the picker. Skipped when PlanReader isn't wired (narrow unit tests).
	if s.plans != nil {
		if err := s.rejectArchivedPlans(ctx, tenantID, planIDs); err != nil {
			return domain.Subscription{}, err
		}

		// Double-billing guard: the new sub's meters must be disjoint from
		// every other live sub of this customer (and from each other). This
		// is the early refusal; the store checks again on the create's
		// transaction, under the customer-rules lock.
		if err := s.rejectMeterOverlap(ctx, tenantID, input.CustomerID, "", "", planIDs); err != nil {
			return domain.Subscription{}, err
		}
	}

	now := s.clock.Now(ctx)

	// Resolve tenant TZ once for all period-boundary snaps below. Day-
	// grade billing (Chargebee / Lago default) snaps both endpoints to
	// 00:00 in tenant TZ so the "Period: <start> - <end>" UI exactly
	// matches the proration math. Without this, a sub created at 14:00
	// on the 1st gets billed for 30/31 days even though the UI shows
	// May 1 → Jun 1 — see service_test.go TestPeriod_DayGradeSnap.
	// The org's billing timezone (ADR-077) — every sub in a tenant bills in
	// the one org zone (default UTC). This resolves it once for the first
	// period's civil-day math; it is NOT snapshotted onto the sub (a per-sub
	// timezone was ADR-074, superseded by ADR-077 — no peer bills each subscription in
	// its own zone, and it caused a divergence class that cost ~8 render bugs).
	loc, err := s.tenantLocation(ctx, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}

	interval, err := s.firstPlanInterval(ctx, tenantID, items)
	if err != nil {
		return domain.Subscription{}, err
	}
	periodStart, periodEnd, billingAnchorDay := firstPeriodFromStart(now, billingTime, interval, loc)

	// ADR-031: in_advance plans get a day-1 invoice covering the upcoming
	// period's base fee. Build it IN THE SAME tx as the subscription insert
	// (ADR-056 coordinator) so a billing failure rolls the whole create back
	// rather than leaving an active sub with no first-period invoice. The old
	// "deferred to next cycle close" backstop was false: the cycle scheduler
	// bills the UPCOMING period and SKIPS the just-elapsed in_advance segment,
	// so a dropped day-1 invoice is a permanent revenue leak. External steps
	// (tax commit + auto-charge) run post-commit via FinalizeOnCreateInvoice.
	var createdInv domain.Invoice
	var haveInv bool
	sub, err := s.store.CreateWithBill(ctx, tenantID, domain.Subscription{
		Code:                      code,
		DisplayName:               displayName,
		CustomerID:                input.CustomerID,
		Status:                    domain.SubscriptionActive,
		BillingTime:               billingTime,
		StartedAt:                 &now,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
		NextBillingAt:             &periodEnd,
		BillingAnchorDay:          billingAnchorDay,
		Items:                     items,
	}, func(tx *sql.Tx, created domain.Subscription) error {
		// Currency pin (ADR-100): the new sub's plans must agree with each
		// other, the profile currency, and the customer's other live subs.
		// It runs here, on the create's transaction after the store took
		// the customer-rules lock. Every writer of those inputs (a create,
		// a profile write) holds that lock until it commits, so these reads
		// on other connections see each of them.
		if err := s.rejectCurrencyMismatch(ctx, tenantID, created.CustomerID, created.ID, planIDs, ""); err != nil {
			return err
		}
		if s.biller == nil {
			return nil
		}
		inv, ok, billErr := s.biller.BillOnCreateTx(ctx, tx, created, now)
		if billErr != nil {
			return fmt.Errorf("first-invoice-on-create: %w", billErr)
		}
		createdInv, haveInv = inv, ok
		return nil
	})
	if err != nil {
		return domain.Subscription{}, err
	}

	// Post-commit external steps (tax commit + auto-charge) — Stripe calls must
	// never ride a DB tx, and the invoice is now durable + atomic with the sub.
	// A failure here is recovered by the existing tax-commit reconciler /
	// auto-charge retry sweep, unlike the lost-invoice case the tx closes.
	if haveInv {
		s.biller.FinalizeOnCreateInvoice(ctx, sub, createdInv)
	}

	return sub, nil
}

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.store.Get(ctx, tenantID, id)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error) {
	return s.store.List(ctx, filter)
}

// ---- Items ----

// PlanChangeInput schedules a plan change on one item: the item moves to
// NewPlanID at the end of the current period.
type PlanChangeInput struct {
	NewPlanID string `json:"new_plan_id"`
}

// ScheduledPlanChange is the plan change SchedulePlanChange wrote: the item,
// which keeps its plan until the change takes effect and carries the pending
// one, and EffectiveAt, the end of the period it was scheduled in.
type ScheduledPlanChange struct {
	Item        domain.SubscriptionItem `json:"item"`
	EffectiveAt time.Time               `json:"effective_at"`
}

// checkPlanChange runs the checks of a plan change before its transaction,
// on reads outside it, and returns the item they ran on.
//
// The plan checks gate the change before it takes effect at the next cycle
// boundary: a change onto an archived plan, a meter another subscription
// bills, another currency or another bill timing is refused now.
func (s *Service) checkPlanChange(ctx context.Context, tenantID, subscriptionID, itemID string, input PlanChangeInput) (domain.SubscriptionItem, error) {
	if input.NewPlanID == "" {
		return domain.SubscriptionItem{}, errs.Required("new_plan_id")
	}
	sub, err := s.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	// An item of another subscription is not found here, so a request cannot
	// change an item through a subscription it did not name (RLS already
	// keeps other tenants out).
	item, ok := findItem(sub.Items, itemID)
	if !ok {
		return domain.SubscriptionItem{}, errs.ErrNotFound
	}
	if sub.Status != domain.SubscriptionActive {
		return domain.SubscriptionItem{}, errs.InvalidState(fmt.Sprintf("Items can only be changed on an active subscription. This one is %s.", sub.Status))
	}

	if input.NewPlanID == item.PlanID {
		return domain.SubscriptionItem{}, errs.Invalid("new_plan_id", "new plan is the same as current plan")
	}
	// Skipped when PlanReader isn't wired (narrow unit tests).
	if s.plans == nil {
		return item, nil
	}
	currentPlan, perr := s.plans.GetPlan(ctx, tenantID, item.PlanID)
	if perr != nil {
		return domain.SubscriptionItem{}, errs.Invalid("items", fmt.Sprintf("plan %q not found", item.PlanID))
	}
	newPlan, perr := s.plans.GetPlan(ctx, tenantID, input.NewPlanID)
	if perr != nil {
		return domain.SubscriptionItem{}, errs.Invalid("new_plan_id", fmt.Sprintf("plan %q not found", input.NewPlanID))
	}
	// Moving onto an archived plan is new business on a retired price
	// (ADR-067) — same guard as subscription.Create. Existing items
	// already on an archived plan keep billing (archive ≠ cancel).
	if newPlan.Status == domain.PlanArchived {
		return domain.SubscriptionItem{}, errs.InvalidState(fmt.Sprintf("plan %q is archived — pick an active plan", input.NewPlanID))
	}
	// Double-billing guard: the new plan's meters must be disjoint from
	// every live sub of the customer and this sub's OTHER items. The
	// changed item is excluded — its outgoing plan stops billing when the
	// new one starts.
	if err := s.rejectMeterOverlap(ctx, tenantID, sub.CustomerID, subscriptionID, itemID, []string{input.NewPlanID}); err != nil {
		return domain.SubscriptionItem{}, err
	}
	// Currency pin (ADR-100): a plan change may not change the currency the
	// subscription bills in, and the sub's other items + profile + other
	// subs must stay coherent. Outgoing plan resolved via the changed item.
	if err := s.guardPlanChangeCurrency(ctx, tenantID, sub, subscriptionID, itemID, input.NewPlanID); err != nil {
		return domain.SubscriptionItem{}, err
	}
	// Mixed-interval guard: the engine's hybrid invoice and the per-sub
	// period anchor assume one interval and one bill timing across items.
	// Without it, a plan change on one item of several would re-anchor the
	// whole sub to that item's new interval and bill the unchanged items
	// over the wrong period (e.g. a monthly item billed a full base over a
	// yearly period — an overcharge).
	hypothetical := make([]domain.SubscriptionItem, 0, len(sub.Items))
	for _, existing := range sub.Items {
		if existing.ID == itemID {
			hypothetical = append(hypothetical, domain.SubscriptionItem{PlanID: input.NewPlanID})
		} else {
			hypothetical = append(hypothetical, existing)
		}
	}
	if err := s.rejectMixedItemIntervals(ctx, tenantID, hypothetical); err != nil {
		return domain.SubscriptionItem{}, err
	}
	// Both legs default to in_arrears for pre-ADR-031 plans, matching the
	// engine's lenient defaults.
	currentTiming := currentPlan.BaseBillTiming
	if currentTiming == "" {
		currentTiming = domain.BillInArrears
	}
	newTiming := newPlan.BaseBillTiming
	if newTiming == "" {
		newTiming = domain.BillInArrears
	}
	// A plan change across bill timings (in_advance ↔ in_arrears) is
	// unsupported — no industry peer documents it as an in-place change
	// (2026-05-21 verification). The operator cancels and starts a new
	// subscription on the target plan. The multi-item check above cannot
	// catch it on a single-item subscription, so it is checked here.
	if currentTiming != newTiming {
		return domain.SubscriptionItem{}, errs.Invalid("new_plan_id", fmt.Sprintf(
			"bill_timing change is not supported on plan-swap (current %s, new %s); cancel the subscription and start a new one with the target plan",
			currentTiming, newTiming))
	}
	return item, nil
}

// SchedulePlanChange schedules the item's move to input.NewPlanID for the end
// of the current period, in a transaction of its own. The checks
// (checkPlanChange) read the item and the subscription before it. The write
// then runs from the state read under the subscription row lock (#1270), and
// queues subscription.pending_change.scheduled on the same transaction. The
// close of the period applies the change (ApplyDuePendingItemPlansAtomic),
// and a later schedule on the item replaces this one.
//
// A change that committed in between is seen under the lock, not
// overwritten: a plan change whose checks ran on another plan (bill timing,
// interval, meters, currency) is refused with item_changed rather than
// written unchecked, and its meter check runs again against the other items
// as they are now.
func (s *Service) SchedulePlanChange(ctx context.Context, tenantID, subscriptionID, itemID string, input PlanChangeInput) (ScheduledPlanChange, error) {
	checked, err := s.checkPlanChange(ctx, tenantID, subscriptionID, itemID, input)
	if err != nil {
		return ScheduledPlanChange{}, err
	}
	var res ScheduledPlanChange
	err = s.store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		sub, item, err := s.lockItemForChange(ctx, tx, tenantID, subscriptionID, checked.ID)
		if err != nil {
			return err
		}
		if sub.Status != domain.SubscriptionActive {
			return errs.InvalidState(fmt.Sprintf("Items can only be changed on an active subscription. This one is %s.", sub.Status))
		}
		// Read after the lock, so the change is stamped after any change that
		// committed before it.
		now := s.clock.Now(ctx)
		// The handler closed an ended period before its read
		// (CloseEndedPeriodFirst); the boundary can pass after that.
		if domain.BillingDueAt(sub, now) {
			return errUnbilledPeriod()
		}
		if input.NewPlanID == item.PlanID {
			return errs.Invalid("new_plan_id", "new plan is the same as current plan")
		}
		if item.PlanID != checked.PlanID {
			return errItemChanged()
		}
		// The meter check before the lock read the subscription's other items
		// as they were then. A plan change scheduled on another item since
		// may bill a meter the new plan bills; run it again now that no
		// change to these items can commit. It refuses only a change that
		// conflicts.
		if err := s.rejectMeterOverlap(ctx, tenantID, sub.CustomerID, subscriptionID, item.ID, []string{input.NewPlanID}); err != nil {
			return err
		}
		// The change takes effect when the period found under the lock ends.
		effectiveAt := now
		if sub.CurrentBillingPeriodEnd != nil {
			effectiveAt = *sub.CurrentBillingPeriodEnd
		}
		updated, err := s.store.SetItemPendingPlanTx(ctx, tx, tenantID, item.ID, input.NewPlanID, effectiveAt)
		if err != nil {
			return err
		}
		// An intent for the next period, not a change to this one. The
		// billing run sends subscription.pending_change.applied when it
		// applies it.
		if err := s.enqueueItemEventTx(ctx, tx, tenantID, subscriptionID, domain.EventSubscriptionPendingChangeScheduled, updated.ID); err != nil {
			return err
		}
		res = ScheduledPlanChange{Item: updated, EffectiveAt: effectiveAt}
		return nil
	})
	return res, err
}

// enqueueItemEventTx queues an item event on the change's tx (ADR-040). It
// carries the subscription as tx reads it after the change, so the event
// shows what GET returns after the commit, and item_id naming the item.
func (s *Service) enqueueItemEventTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID, eventType, itemID string) error {
	return s.store.EnqueueEventTx(ctx, tx, tenantID, subscriptionID, eventType, map[string]any{"item_id": itemID})
}

// lockItemForChange locks the subscription row on tx and returns the
// subscription and the item as they stand under that lock (#1270).
// ErrNotFound when the item was removed, or is not on this subscription.
func (s *Service) lockItemForChange(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID, itemID string) (domain.Subscription, domain.SubscriptionItem, error) {
	sub, err := s.store.LockForItemChangeTx(ctx, tx, tenantID, subscriptionID)
	if err != nil {
		return domain.Subscription{}, domain.SubscriptionItem{}, err
	}
	item, ok := findItem(sub.Items, itemID)
	if !ok {
		return domain.Subscription{}, domain.SubscriptionItem{}, errs.ErrNotFound
	}
	return sub, item, nil
}

// findItem returns the live item itemID among items.
func findItem(items []domain.SubscriptionItem, itemID string) (domain.SubscriptionItem, bool) {
	for _, it := range items {
		if it.ID == itemID {
			return it, true
		}
	}
	return domain.SubscriptionItem{}, false
}

// errItemChanged refuses a change whose checks were computed from items that
// another change replaced before this one took the subscription row lock
// (#1270).
func errItemChanged() error {
	return errs.InvalidState("The subscription's items changed while this request was running. Refresh the page and try again.").WithCode("item_changed")
}

// sameItems reports whether two reads of a subscription's live items hold
// the same items on the same plans at the same quantities.
func sameItems(a, b []domain.SubscriptionItem) bool {
	if len(a) != len(b) {
		return false
	}
	byID := make(map[string]domain.SubscriptionItem, len(a))
	for _, it := range a {
		byID[it.ID] = it
	}
	for _, it := range b {
		was, ok := byID[it.ID]
		if !ok || was.PlanID != it.PlanID || was.Quantity != it.Quantity {
			return false
		}
	}
	return true
}

// sameIntervals reports whether two reads of a subscription's billing
// intervals hold the same rows on item, plan, quantity and start. Every write
// that alters what is billed writes a row, so it shows here even when the
// live items read the same. ends_at is left out: a cancel's seal writes it on
// its own transaction before it compares.
func sameIntervals(a, b []domain.ItemInterval) bool {
	if len(a) != len(b) {
		return false
	}
	type key struct {
		item, plan string
		quantity   int64
		start      int64
	}
	count := make(map[key]int, len(a))
	for _, iv := range a {
		count[key{iv.SubscriptionItemID, iv.PlanID, iv.Quantity, iv.StartsAt.UnixNano()}]++
	}
	for _, iv := range b {
		k := key{iv.SubscriptionItemID, iv.PlanID, iv.Quantity, iv.StartsAt.UnixNano()}
		if count[k] == 0 {
			return false
		}
		count[k]--
	}
	return true
}

// finishReliefThenCollect runs the post-commit legs of a committed cancel, in
// this order (ADR-118, amended 2026-10-19):
//
//  1. FinishRelief issues the relief's credit notes. A paid share's note puts
//     its credit on the customer's balance.
//  2. FinalizeOnCreateInvoice commits the tax of the invoice the change wrote,
//     if it wrote one, and collects it. Collection applies the balance before
//     it charges the card (ADR-088), so the relief reduces this invoice.
//
// In the other order a card on file was charged the whole final invoice of a
// cancel, and the relief was left on the balance of a customer with no
// subscription. With no card, the no-card email and no-payment dunning went
// out for the whole amount.
//
// If a step fails here, the credit notes, the tax commit and the collection
// are each picked up by their own sweep (RetryPendingClawbackIssue,
// RetryPendingTaxCommit, the auto-charge sweep). The final invoice's
// invoice.finalized and each relief void's invoice.voided need none: they
// committed with the change.
func (s *Service) finishReliefThenCollect(ctx context.Context, sub domain.Subscription, r domain.Relief, inv domain.Invoice) {
	// The change has committed, so both legs run to the end even if the
	// caller's context ends now: an API request's timeout or a client
	// disconnect, a billing run stopping on shutdown or a lost lease, a
	// dunning tick stopping. Collection already ignores the caller's
	// cancellation (CollectInvoice). If the relief did not, Issue failed on
	// its first database call, and the card was charged the whole final
	// invoice with the credit left on the balance (#1286 review). Each Stripe
	// call is bounded by the client's own 30s timeout, and shutdown's
	// published budget bounds how long the process waits for this.
	ctx = context.WithoutCancel(ctx)
	if s.biller == nil {
		return
	}
	if err := s.biller.FinishRelief(ctx, sub, r); err != nil {
		// An Issue call returned an error and the note is not issued, so it
		// has reduced nothing yet. This call then does not collect the
		// change's invoice: collected now, the card would be charged the
		// whole of it, and the credit would reach the balance later. The
		// invoice was queued for collection when it was created, and its tax
		// commit has a sweep. A billing run issues relief drafts before it
		// collects queued invoices (clawback_issue before the auto-charge
		// step). Not covered: a note
		// that keeps failing is followed by a full charge on the next run; a
		// run already inside its auto-charge step when this commits
		// charges the invoice before the note is retried; and a draft Issue
		// holds (its source is a draft, or its payment is in flight) is not
		// an error, so the invoice is collected in full here, as before.
		slog.ErrorContext(ctx, "relief credit note not issued; this call does not collect the change's invoice",
			"subscription_id", sub.ID, "invoice_id", inv.ID, "error", err)
		return
	}
	if inv.ID != "" {
		s.biller.FinalizeOnCreateInvoice(ctx, sub, inv)
	}
}

// CancelPendingItemChange clears a scheduled plan change on a single item.
// canceled is true only when this call cleared the change. The store then
// queues subscription.pending_change.canceled in the clear's transaction
// (Store.ClearItemPendingPlan), and the caller writes its audit row.
// Idempotent: with nothing scheduled, or a change another cancel cleared
// first, it returns the unchanged item with canceled false, and nothing is
// written or queued.
func (s *Service) CancelPendingItemChange(ctx context.Context, tenantID, subscriptionID, itemID string) (item domain.SubscriptionItem, canceled bool, err error) {
	item, err = s.store.GetItem(ctx, tenantID, itemID)
	if err != nil {
		return domain.SubscriptionItem{}, false, err
	}
	if item.SubscriptionID != subscriptionID {
		return domain.SubscriptionItem{}, false, errs.ErrNotFound
	}
	if item.PendingPlanID == "" {
		return item, false, nil
	}
	// A pending change due at a boundary that has passed has taken effect,
	// even if the billing run has not closed the period yet: the close runs
	// first and applies it, and the cancel is then refused rather than
	// reported as a cancel.
	if _, err := s.CloseEndedPeriodFirst(ctx, tenantID, subscriptionID); err != nil {
		return domain.SubscriptionItem{}, false, err
	}
	after, err := s.store.GetItem(ctx, tenantID, itemID)
	if err != nil {
		return domain.SubscriptionItem{}, false, err
	}
	if after.PendingPlanID == "" {
		after, err = pendingChangeGone(item, after)
		return after, false, err
	}
	cleared, err := s.store.ClearItemPendingPlan(ctx, tenantID, itemID)
	if err == nil {
		return cleared, true, nil
	}
	if !errors.Is(err, ErrNoPendingChange) {
		return domain.SubscriptionItem{}, false, err
	}
	// Another cancel, or the boundary apply, committed between the read
	// above and the clear's lock.
	after, err = s.store.GetItem(ctx, tenantID, itemID)
	if err != nil {
		return domain.SubscriptionItem{}, false, err
	}
	after, err = pendingChangeGone(item, after)
	return after, false, err
}

// pendingChangeGone answers a cancel of the change item had scheduled when
// after, a later read of the item, has none: it took effect (the item is on
// the scheduled plan) and the cancel is refused, or another cancel cleared
// it and after is returned unchanged.
func pendingChangeGone(item, after domain.SubscriptionItem) (domain.SubscriptionItem, error) {
	if after.PlanID == item.PendingPlanID {
		return domain.SubscriptionItem{}, errs.InvalidState("the pending plan change already took effect when the billing period ended")
	}
	return after, nil
}

// cancelActorLabel derives the timeline's "canceled by …" vocabulary
// (ADR-090 D16). The machinery that decided the cancel names itself via
// WithCancelOrigin (the dunning adapter stamps "dunning"), and that stamp
// wins over a request identity on ctx. Without a stamp, a dashboard session
// or API key reads as "operator", a stamped customer actor as "customer",
// and a background cancel is honestly "system".
//
// The SAME function feeds the outbound subscription.canceled webhook
// (postgres.go, enqueued in the cancel tx), so the webhook and the audit
// row can never disagree about who canceled.
func cancelActorLabel(ctx context.Context) string {
	if origin := CancelOrigin(ctx); origin != "" {
		return origin
	}
	switch actorType, _ := audit.ResolveActor(ctx); actorType {
	case "user", "api_key":
		return "operator"
	case "customer":
		return "customer"
	}
	return "system"
}

type cancelOriginKey struct{}

// WithCancelOrigin stamps the background machinery driving a cancel (e.g.
// "dunning") so both the ADR-090 audit row and the outbound
// subscription.canceled webhook — written in the SAME transaction — name it
// identically. Request-driven cancels need no stamp: ResolveActor already
// answers who they were.
func WithCancelOrigin(ctx context.Context, origin string) context.Context {
	return context.WithValue(ctx, cancelOriginKey{}, origin)
}

// CancelOrigin reads the stamp set by WithCancelOrigin ("" when unset).
func CancelOrigin(ctx context.Context) string {
	origin, _ := ctx.Value(cancelOriginKey{}).(string)
	return origin
}

// closeEndedPeriods closes the periods of an active subscription that have
// ended and that the billing run has not closed yet. The billing run closes a
// period on its first tick after the boundary (up to an hour today, longer
// after downtime or a failed attempt), and until then the row still describes
// the ended period. A write that lands in that gap would act on the ended
// period, and the close would then read the result: a cancel scheduled "at
// period end" would cancel retroactively at the boundary, a pause or resume
// would decide the ended period's invoice, a plan change would be scheduled
// for a boundary that has passed. So every subscription write runs this
// first, and then
// acts on the period that is running, as if the billing run had gone first.
//
// The close is the billing run's own attempt (DueBiller.BillDue): the period
// CAS, catch-up over several periods and the failure record (ADR-119). Its
// error is logged here, not returned: the engine has already logged and saved
// it, and the caller learns the outcome from the returned row (still due or
// not).
//
// grace is the invoice grace the close waits for (ADR-120). The operator's
// writes pass 0: the operator is acting now, so the ended period closes now.
// Dunning's final pause and cancel pass INVOICE_GRACE_PERIOD (amendment
// 2026-10-22): periods past their grace are closed, and a period still
// inside it is left open and answered with *InsideInvoiceGraceError, so the
// action runs when the grace ends and usage arriving inside the grace is on
// the invoice. The close itself honours the grace, and the check after it
// reads the row at the same now, so no period inside its grace is closed
// however the boundary and this call interleave.
//
// closed reports whether an attempt ran; sub is the row read after it.
func (s *Service) closeEndedPeriods(ctx context.Context, tenantID, id string, grace time.Duration) (sub domain.Subscription, closed bool, err error) {
	sub, err = s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	now := s.clock.Now(ctx)
	if s.dueBiller == nil || sub.Status != domain.SubscriptionActive || !domain.BillingDueAt(sub, now) {
		return sub, false, nil
	}
	// The close honours the grace (BillDue closes no period still inside it),
	// so the one guard is the check after it: whatever is still due at now but
	// not at now less the grace waits. A period inside its grace on the first
	// read is left as it was and answered the same way.
	if _, billErr := s.dueBiller.BillDue(ctx, tenantID, id, grace); billErr != nil {
		slog.WarnContext(ctx, "billing the ended period before a subscription write failed",
			"subscription_id", id, "tenant_id", tenantID, "error", billErr)
	}
	sub, err = s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, true, err
	}
	if insideInvoiceGrace(sub, now, grace) {
		// The periods past their grace are closed (none, or several on a
		// catch-up); the newest waits.
		return sub, true, graceWait(sub, grace)
	}
	return sub, true, nil
}

// insideInvoiceGrace reports whether sub has a due instant that has come at
// now but whose grace has not passed.
func insideInvoiceGrace(sub domain.Subscription, now time.Time, grace time.Duration) bool {
	return grace > 0 && domain.BillingDueAt(sub, now) && !domain.BillingDueAt(sub, now.Add(-grace))
}

func graceWait(sub domain.Subscription, grace time.Duration) *InsideInvoiceGraceError {
	return &InsideInvoiceGraceError{Until: domain.DueInstant(sub).Add(grace).Truncate(time.Microsecond)}
}

// errUnbilledPeriod is the refusal of a write that would act on a period that
// ended and could not be closed. Code unbilled_period, the same answer an
// immediate cancel gives (billing.Engine.priceFinalOnCancel).
func errUnbilledPeriod() error {
	return errs.InvalidState("this subscription has a billing period that ended and is not invoiced yet; retry billing for this subscription, then try again").
		WithCode("unbilled_period")
}

// CloseEndedPeriodFirst is the pre-step every subscription write other than
// Cancel runs before it reads the subscription it plans from (see
// closeEndedPeriods). It returns the row after the close. When the close could
// not bill (billing failing, waiting or parked), the write is refused with
// unbilled_period rather than acting on the ended period; retry-billing is the
// operator's way out. A plan change calls it before it reads the period it
// schedules for.
//
// A subscription with no items is not refused: with nothing to bill, there is
// nothing on the ended period a write could change.
func (s *Service) CloseEndedPeriodFirst(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.closeEndedPeriodFirstWithin(ctx, tenantID, id, 0)
}

// closeEndedPeriodFirstWithin is CloseEndedPeriodFirst waiting for grace (see
// closeEndedPeriods). A period inside its grace answers
// *InsideInvoiceGraceError.
func (s *Service) closeEndedPeriodFirstWithin(ctx context.Context, tenantID, id string, grace time.Duration) (domain.Subscription, error) {
	sub, _, err := s.closeEndedPeriods(ctx, tenantID, id, grace)
	if err != nil {
		return domain.Subscription{}, err
	}
	if sub.Status == domain.SubscriptionActive && len(sub.Items) > 0 && domain.BillingDueAt(sub, s.clock.Now(ctx)) {
		return domain.Subscription{}, errUnbilledPeriod()
	}
	return sub, nil
}

// Cancel returns the canceled subscription, the cents-amount of any
// cancel-proration credit granted (0 when none — in_arrears sub,
// clean cancel, unpaid source invoice), and an error. The cancel's own
// audit row, written in the cancel transaction (ADR-090), carries the
// credit amount so the activity timeline shows "Subscription canceled ·
// Prorated credit $X.XX" (industry standard — Stripe / Lago / Chargebee /
// Orb all surface the credit on the subscription timeline, not just the
// customer's credit balance).
//
// It is the operator's cancel: an ended period is closed now, inside its
// invoice grace or not. Dunning cancels through CancelForDunning.
//
// The final invoice and the relief are priced before the cancel's
// transaction (ADR-139). When the subscription changes in between twice in a
// row (its period, a threshold invoice, its items), the cancel writes nothing
// and returns ErrWatermarkMoved; the handler answers 409 concurrent_change.
// An ended period that an attempt closed first stays billed.
func (s *Service) Cancel(ctx context.Context, tenantID, id string) (domain.Subscription, int64, error) {
	return s.cancel(ctx, tenantID, id, 0)
}

// CancelForDunning is dunning's cancel final action. It is Cancel, except
// that it does not close a period still inside its invoice grace: it answers
// *InsideInvoiceGraceError and changes nothing, and dunning runs it again
// when the grace ends (ADR-120 amendment 2026-10-22). Dunning's context is
// bound to its instant, so both attempts cancel at that instant; a period
// moved past it answers ErrWatermarkMoved, and dunning runs the action again
// later with a new instant.
func (s *Service) CancelForDunning(ctx context.Context, tenantID, id string) (domain.Subscription, int64, error) {
	return s.cancel(ctx, tenantID, id, s.invoiceGrace)
}

// cancelAttempts is how many times a cancel plans its bill. The bill is
// priced before the cancel's transaction (ADR-139), and something it read can
// change before that transaction locks the row: a period close or a threshold
// invoice. The cancel then wrote nothing, so it plans again
// from the new row. A second change answers ErrWatermarkMoved: a subscription
// two writers keep changing is not this call's to win by looping.
const cancelAttempts = 2

// cancel runs cancelOnce up to cancelAttempts times, each on the caller's
// instant (a request's or dunning's), so a second attempt cancels at the
// same instant as the first.
func (s *Service) cancel(ctx context.Context, tenantID, id string, grace time.Duration) (domain.Subscription, int64, error) {
	var err error
	for attempt := 1; attempt <= cancelAttempts; attempt++ {
		var canceled domain.Subscription
		var credited int64
		canceled, credited, err = s.cancelOnce(ctx, tenantID, id, grace)
		if !errors.Is(err, ErrWatermarkMoved) {
			return canceled, credited, err
		}
		slog.InfoContext(ctx, "cancel: the subscription changed while the cancel was priced; nothing was written",
			"subscription_id", id, "tenant_id", tenantID, "attempt", attempt)
	}
	return domain.Subscription{}, 0, err
}

// errAlreadyTerminated is a cancel's answer for a row that is not active.
// The store gives the same answer when its compare-and-set finds
// the row so.
func errAlreadyTerminated(status domain.SubscriptionStatus) error {
	return errs.InvalidState(fmt.Sprintf("cannot cancel %s subscription (already terminated)", status))
}

// plannedCancel is one cancel's bill, planned before its transaction: the
// row and the billing-interval rows it was priced from, and the writer the
// plan returned. write is nil when no biller is wired.
type plannedCancel struct {
	sub       domain.Subscription
	intervals []domain.ItemInterval
	write     BillWriter
}

// planCancel reads sub's billing-interval rows and plans the bill of sub
// canceled at at, with no transaction open.
func (s *Service) planCancel(ctx context.Context, tenantID string, sub domain.Subscription, at time.Time) (plannedCancel, error) {
	pc := plannedCancel{sub: sub}
	if s.biller == nil {
		return pc, nil
	}
	intervals, err := s.store.ListItemIntervals(ctx, tenantID, sub.ID)
	if err != nil {
		return plannedCancel{}, fmt.Errorf("read billing intervals: %w", err)
	}
	w, err := s.biller.PlanCancelBill(ctx, sub, at)
	if err != nil {
		return plannedCancel{}, err
	}
	pc.intervals, pc.write = intervals, w
	return pc, nil
}

// writeTx runs on the cancel's transaction, after its compare-and-set proved
// the period (ADR-139). Every item writer locks the subscription row first,
// so with the row held it proves the items: the live items read on tx
// (locked.Items) must be the ones planned (sameItems), and the
// billing-interval rows read on tx must be the ones read before the plan
// (sameIntervals). Either change answers ErrWatermarkMoved, and nothing is
// written. Then the writer writes the plan.
func (pc plannedCancel) writeTx(ctx context.Context, tx *sql.Tx, store Store, locked domain.Subscription) (domain.Invoice, domain.Relief, func(), error) {
	if pc.write == nil {
		return domain.Invoice{}, domain.Relief{}, func() {}, nil
	}
	if !sameItems(locked.Items, pc.sub.Items) {
		return domain.Invoice{}, domain.Relief{}, nil, ErrWatermarkMoved
	}
	onTx, err := store.ListItemIntervalsTx(ctx, tx, locked.ID)
	if err != nil {
		return domain.Invoice{}, domain.Relief{}, nil, fmt.Errorf("read billing intervals on the cancel's transaction: %w", err)
	}
	if !sameIntervals(onTx, pc.intervals) {
		return domain.Invoice{}, domain.Relief{}, nil, ErrWatermarkMoved
	}
	return pc.write(ctx, tx, locked)
}

// cancelOnce is one attempt of a cancel: read, plan, then write in one
// transaction. ErrWatermarkMoved means nothing was written and the cancel can
// plan again.
func (s *Service) cancelOnce(ctx context.Context, tenantID, id string, grace time.Duration) (domain.Subscription, int64, error) {
	// A cancel can arrive after the period ended and before the billing run
	// closed it. No run bills a canceled subscription, so the ended periods
	// are closed first, through the run's own attempt (period CAS, catch-up
	// over several periods, failure record). The cancel below then lands
	// inside the current period, as if the run had gone first.
	//
	// The attempt's error is not returned: the engine has logged and saved
	// it, and the final-invoice step below refuses the cancel (code
	// unbilled_period) for as long as a period is left unbilled.
	sub, closed, err := s.closeEndedPeriods(ctx, tenantID, id, grace)
	if err != nil {
		return domain.Subscription{}, 0, err
	}
	if sub.Status == domain.SubscriptionCanceled {
		if closed {
			// A cancel scheduled for the period's end fired when the attempt
			// closed that period, with its own invoice, audit row and event.
			// The subscription is canceled, which is what was asked for.
			return sub, 0, nil
		}
		return domain.Subscription{}, 0, errAlreadyTerminated(sub.Status)
	}

	// The cancel instant is the caller's (a request's or dunning's). Priced
	// from a row whose period starts after it, the final invoice would bill
	// nothing and the relief would skip the new period's prebill, while the
	// compare-and-set passes on that row: the subscription would be canceled
	// with the new period unrelieved. So that row is not
	// planned. The next attempt, on the same instant, refuses it again, and
	// the cancel answers ErrWatermarkMoved (a 409); a new request takes a new
	// instant.
	at := clock.Now(ctx)
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodStart.After(at) {
		return domain.Subscription{}, 0, ErrWatermarkMoved
	}

	// The final partial-period invoice (in_arrears prorated base and usage
	// from current_period_start to canceled_at) and the relief are priced
	// first, with no transaction open, so the tax call holds no lock
	// (ADR-139). They are written in the cancel's tx (ADR-056, ADR-118),
	// whose first statement is a compare-and-set on the period this plan was
	// priced from. A billing failure then rolls the cancel back: a canceled
	// subscription with an uninvoiced partial period is revenue that no
	// reconciler recovers. That includes a period that ended unbilled
	// (canceled_at at or after current_period_end): the biller refuses it.
	// The writer writes the relief before it numbers the final invoice, the
	// lock order every credit-note writer keeps. Neither write applies
	// credits. After commit the relief is issued first and the final invoice
	// collected second, so the relief's balance credit reduces this invoice
	// (finishReliefThenCollect).
	plan, err := s.planCancel(ctx, tenantID, sub, at)
	if err != nil {
		return domain.Subscription{}, 0, err
	}
	var finalInv domain.Invoice
	afterBillCommit := func() {}
	var relief domain.Relief
	canceled, err := s.store.CancelAtomicWithBill(ctx, tenantID, id, SnapshotOf(sub), at, func(tx *sql.Tx, c domain.Subscription) error {
		// ADR-090 in-tx emission runs at the END of this closure (emitCancelAudit)
		// so the atomic-path credit amount can ride the row — but it fires
		// UNCONDITIONALLY: audit coverage must not be conditioned on the
		// unrelated biller dependency (a biller-less construction still
		// flips the sub to canceled).
		emitCancelAudit := func(r domain.Relief, currency string) error {
			if s.audit == nil {
				return nil
			}
			meta := map[string]any{
				"customer_id": c.CustomerID,
				"plan_ids":    planIDsFromItems(c.Items),
				"canceled_by": cancelActorLabel(ctx),
			}
			addReliefMeta(meta, r, currency)
			if auditErr := s.audit.LogInTx(ctx, tx, audit.Entry{
				Action:        domain.AuditActionCancel,
				ResourceType:  "subscription",
				ResourceID:    c.ID,
				ResourceLabel: c.Code,
				Metadata:      meta,
			}); auditErr != nil {
				return fmt.Errorf("audit emission: %w", auditErr)
			}
			return nil
		}
		// The writer's error names the step that failed: the final invoice or
		// the relief. Any failure rolls the whole cancel back.
		inv, r, afterCommit, billErr := plan.writeTx(ctx, tx, s.store, c)
		if billErr != nil {
			return billErr
		}
		finalInv, relief, afterBillCommit = inv, r, afterCommit

		return emitCancelAudit(r, inv.Currency)
	})
	if err != nil {
		return domain.Subscription{}, 0, err
	}
	afterBillCommit()

	// Post-commit legs; Stripe calls must never ride a DB tx. The relief and
	// the final invoice are durable and atomic with the cancel. The relief's
	// credit notes are issued first, then the final invoice's tax is
	// committed and it is collected, so the relief's balance credit reduces
	// it (ADR-088; ADR-118 amendment of 2026-10-19).
	s.finishReliefThenCollect(ctx, canceled, relief, finalInv)

	// The credited amount stamps the timeline's "Prorated credit $X.XX" line.
	var prorationCreditCents int64
	if s.biller != nil {
		prorationCreditCents = relief.CreditedCents
	}
	return canceled, prorationCreditCents, nil
}

// RetryBillingResult is what one retry-billing call did.
type RetryBillingResult struct {
	// Subscription is the row re-read after the attempt. Its BillingFailure
	// is set when the attempt failed and the failure was saved.
	Subscription domain.Subscription
	// InvoicesGenerated counts the period-close invoices the attempt created.
	// A period with nothing to bill closes with no invoice, so 0 does not
	// mean failure.
	InvoicesGenerated int
	// StillDue is true when, after the attempt, the subscription has no saved
	// failure and is still due: the attempt did not complete and nothing was
	// saved (a lost connection, a deadlock abort, a failed failure-write).
	// The subscription is unbilled; the next billing run attempts it.
	StillDue bool
}

// RetryBilling is the operator's exit from a failing or parked subscription
// (ADR-119): POST /v1/subscriptions/{id}/retry-billing.
//
// It clears the saved failure record and writes the audit row in one
// transaction, then bills the subscription inline with the same attempt the
// billing run makes. Clear first, then attempt, for three reasons: the audit
// row shares a transaction with a real state change; repeated clicks can
// never park a subscription, because each one starts the count again; and the
// attempt needs no special path past the gate.
//
// A subscription with no live record answers InvalidState (409, code
// billing_not_failing) and writes nothing. Once the clear has committed, the
// attempt's outcome is never an error. It is one of three results:
//
//   - Billed, or nothing was left to bill: no BillingFailure, StillDue false.
//   - Failed again, and the failure was saved: BillingFailure is set (attempt
//     1, next attempt in 15 minutes) and the billing run resumes on its own.
//     This includes an attempt that returned cleanly but left the
//     subscription due.
//   - The attempt did not complete and nothing was saved (a lost connection,
//     a deadlock abort, a failure-write that failed): no BillingFailure,
//     StillDue true. The next billing run attempts the subscription.
//
// The third is deliberately not an error. The clear and its audit row are
// committed, so a caller that retried after a 5xx would get 409
// billing_not_failing for a subscription that is still unbilled.
//
// If the process dies after the clear commits and before the bill, the
// subscription is simply due and healthy, and the next billing run bills it.
func (s *Service) RetryBilling(ctx context.Context, tenantID, id string) (RetryBillingResult, error) {
	sub, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return RetryBillingResult{}, err
	}

	if _, err := s.store.ClearBillingFailure(ctx, tenantID, id, func(tx *sql.Tx, cleared domain.BillingFailure) error {
		if s.audit == nil {
			return nil
		}
		// ADR-090: the row rides the clear's transaction, so there is never
		// an un-park without its evidence, nor evidence of one that rolled
		// back.
		if auditErr := s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "subscription",
			ResourceID:    sub.ID,
			ResourceLabel: sub.Code,
			Metadata: map[string]any{
				"action":            domain.SubAuditBillingRetried,
				"customer_id":       sub.CustomerID,
				"attempts_before":   cleared.Attempts,
				"was_parked":        cleared.Parked,
				"last_error_before": cleared.LastError,
				"failed_at_before":  cleared.FailedAt.UTC(),
			},
		}); auditErr != nil {
			return fmt.Errorf("audit emission: %w", auditErr)
		}
		return nil
	}); err != nil {
		return RetryBillingResult{}, err
	}

	// After commit, on the request ctx. The engine saves a counted failure and
	// logs every failure, including its own reads. The error is not returned
	// to the operator (see above); the outcome is read off the re-read row.
	var res RetryBillingResult
	var billErr error
	if s.dueBiller != nil {
		res.InvoicesGenerated, billErr = s.dueBiller.BillDue(ctx, tenantID, id, 0)
	}

	res.Subscription, err = s.store.Get(ctx, tenantID, id)
	if err != nil {
		return RetryBillingResult{}, err
	}
	res.StillDue = res.Subscription.BillingFailure == nil && domain.BillingDueAt(res.Subscription, s.clock.Now(ctx))
	if billErr != nil && res.Subscription.BillingFailure == nil {
		// The one outcome with no saved record to show for it.
		slog.Warn("retry-billing: the attempt failed and no failure was saved; the next billing run attempts the subscription",
			"subscription_id", id, "tenant_id", tenantID, "still_due", res.StillDue, "error", billErr)
	}
	return res, nil
}

// ScheduleCancel schedules the subscription to cancel at the end of the
// period that is running: that period's close bills it and cancels the
// subscription (the store's FireScheduledCancellationTx), and skips the next
// period's in-advance base fee. Calling it again on a subscription already
// scheduled leaves the schedule as it is; the store still moves updated_at
// and queues subscription.cancel_scheduled again. A canceled subscription is
// refused with InvalidState.
func (s *Service) ScheduleCancel(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	// "Period end" is the end of the period that is running. In the gap
	// after a boundary the row still holds the ended period, and a flag set
	// there would cancel retroactively at that boundary.
	sub, err := s.CloseEndedPeriodFirst(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	if sub.Status != domain.SubscriptionActive {
		return domain.Subscription{}, errs.InvalidState(fmt.Sprintf("A %s subscription can't be scheduled to cancel.", sub.Status))
	}
	return s.store.ScheduleCancellation(ctx, tenantID, id)
}

// ClearScheduledCancel undoes any prior schedule. The store queues
// subscription.cancel_cleared in the clear's transaction. Idempotent: a row
// without a schedule returns unchanged, with cleared false. Nothing was
// written or queued then, and the caller writes no audit row.
//
// A schedule whose boundary has passed has already taken effect, even if the
// billing run has not closed the period yet: the close runs first and fires
// it, and the clear is then refused rather than reported as a clear.
func (s *Service) ClearScheduledCancel(ctx context.Context, tenantID, id string) (domain.Subscription, bool, error) {
	before, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	after, err := s.CloseEndedPeriodFirst(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	if before.Status == domain.SubscriptionActive && after.Status == domain.SubscriptionCanceled {
		return domain.Subscription{}, false, errs.InvalidState("the scheduled cancel already took effect when the billing period ended; the subscription is canceled")
	}
	sub, err := s.store.ClearScheduledCancellation(ctx, tenantID, id)
	if errors.Is(err, ErrNoScheduledCancel) {
		// Idempotent for the operator: nothing changed, nothing queued.
		sub, err = s.store.Get(ctx, tenantID, id)
		return sub, false, err
	}
	if err != nil {
		return domain.Subscription{}, false, err
	}
	return sub, true, nil
}

// PauseCollectionInput carries the collection-pause intent. Behavior is
// required and must be one of the supported modes (v1: keep_as_draft).
// ResumesAt is optional; once it passes, the resume sweep lifts the pause,
// dated at ResumesAt (ProcessExpiredPauseCollections). A period that
// ended before ResumesAt still closes first, as a draft. When nil, only an
// explicit DELETE clears it.
type PauseCollectionInput struct {
	Behavior  domain.PauseCollectionBehavior `json:"behavior"`
	ResumesAt *time.Time                     `json:"resumes_at,omitempty"`
}

// PauseCollection sets the operator's Stripe-parity collection-pause state.
// The subscription's status is not touched. The cycle keeps advancing;
// while pause_collection is non-null the engine generates each new invoice
// as a draft, so it is not finalized, not charged and starts no dunning run.
// The pause is the operator's (set_by=operator), also when it replaces a
// dunning pause, so a payment no longer lifts it. Dunning pauses through
// PauseCollectionForDunning.
//
// It does not stop collection on invoices finalized before the pause. A
// dunning run already open on one keeps its retry schedule and charges the
// customer's default card, as Stripe keeps retrying invoices created before a
// pause unless they are voided. Only automatic collection (the collect after
// a finalize, the queued auto-charge and the charge when a card is added)
// skips a paused subscription. To stop an
// open run, void the invoice or mark it uncollectible (ADR-036, amended
// 2026-10-22).
//
// Idempotent: a second call with the same input replaces the row's
// pause_collection_* columns with the same values. Switching from one
// resumes_at to another is supported because each call is a full
// replacement.
func (s *Service) PauseCollection(ctx context.Context, tenantID, id string, input PauseCollectionInput) (domain.Subscription, error) {
	if input.Behavior == "" {
		return domain.Subscription{}, errs.Invalid("behavior", "behavior is required")
	}
	if input.Behavior != domain.PauseCollectionKeepAsDraft {
		// The old message claimed uncollectible "does not yet exist" —
		// false since ADR-064 shipped mark-uncollectible as a live endpoint
		// AND a dunning final action; the API was lying about the product
		// to exactly the API-first engineers evaluating it (2026-07-06
		// truth pass). The honest reason the other behaviors are deferred:
		// pause-time auto-void / auto-mark-uncollectible of each cycle's
		// draft touches five invoice-writer sites and no design partner has
		// asked for Stripe's void/mark_uncollectible pause flavors yet.
		return domain.Subscription{}, errs.Invalid("behavior",
			"only 'keep_as_draft' is supported today — paused cycles keep drafting invoices without collecting; the 'void' and 'mark_uncollectible' pause behaviors (auto-resolving each cycle's draft) are not implemented yet")
	}

	// The ended period's invoice follows the pause state at its end, so a
	// pause landing after the boundary must not turn it into a draft.
	if _, err := s.CloseEndedPeriodFirst(ctx, tenantID, id); err != nil {
		return domain.Subscription{}, err
	}

	pc := domain.PauseCollection{Behavior: input.Behavior}
	if input.ResumesAt != nil {
		ts := input.ResumesAt.UTC()
		if !ts.After(s.clock.Now(ctx)) {
			return domain.Subscription{}, errs.Invalid("resumes_at", "must be in the future")
		}
		pc.ResumesAt = &ts
	}

	sub, err := s.store.SetPauseCollection(ctx, tenantID, id, pc, s.resumeAudit())
	if err != nil {
		return domain.Subscription{}, err
	}

	if s.audit != nil {
		meta := map[string]any{
			"action":       domain.SubAuditCollectionPaused,
			"customer_id":  sub.CustomerID,
			"behavior":     string(input.Behavior),
			"triggered_by": "operator",
		}
		if sub.PauseCollection != nil && sub.PauseCollection.ResumesAt != nil {
			meta["resumes_at"] = sub.PauseCollection.ResumesAt.UTC()
		}
		_ = s.audit.Log(ctx, tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, meta)
	}

	return sub, nil
}

// PauseCollectionForDunning is dunning's pause final action for the unpaid
// invoice invoiceID. applied reports whether collection is paused when it
// returns: true when this call paused it, and when a pause was already in
// force (the operator's, which it leaves as it is, this run's earlier
// attempt, or another invoice's dunning pause). It is false when the invoice
// was paid before the pause could land; nothing is paused then.
//
// The "Collection paused" audit row and the subscription.collection_paused
// event (triggered_by dunning) are written in the pause's transaction, and
// only when this call paused collection. A re-attempted exhaustion that
// finds the pause in force writes neither again. One that finds no pause,
// because the operator resumed collection after the first attempt, pauses
// again and writes both again.
//
// The pause lifts when invoiceID is paid (ADR-036 amendment 2026-10-22,
// PostgresStore.ReleaseDunningPauseTx). Dunning never resumes collection
// itself.
func (s *Service) PauseCollectionForDunning(ctx context.Context, tenantID, id, invoiceID string) (bool, error) {
	// The ended period's invoice follows the pause state at its end, as
	// for an operator's pause. Unlike the operator's, this close waits for
	// the invoice grace: inside it nothing is paused, the answer is
	// *InsideInvoiceGraceError, and dunning pauses when the grace ends
	// (ADR-120 amendment 2026-10-22).
	if _, err := s.closeEndedPeriodFirstWithin(ctx, tenantID, id, s.invoiceGrace); err != nil {
		return false, err
	}
	var auditTx func(tx *sql.Tx, sub domain.Subscription) error
	if s.audit != nil {
		auditTx = func(tx *sql.Tx, sub domain.Subscription) error {
			if err := s.audit.LogInTx(ctx, tx, audit.Entry{
				Action:        domain.AuditActionUpdate,
				ResourceType:  "subscription",
				ResourceID:    sub.ID,
				ResourceLabel: sub.Code,
				Metadata: map[string]any{
					"action":       domain.SubAuditCollectionPaused,
					"customer_id":  sub.CustomerID,
					"behavior":     string(domain.PauseCollectionKeepAsDraft),
					"triggered_by": "dunning",
					"invoice_id":   invoiceID,
				},
			}); err != nil {
				return fmt.Errorf("audit emission: %w", err)
			}
			return nil
		}
	}
	_, outcome, err := s.store.SetDunningPause(ctx, tenantID, id, invoiceID, auditTx, s.resumeAudit())
	if err != nil {
		return false, err
	}
	return outcome != DunningPauseInvoiceSettled, nil
}

// ResumeCollection clears any active collection-pause. The store queues
// subscription.collection_resumed (triggered_by operator) in the resume's
// transaction, and this method writes the audit row. Idempotent: a row
// without an active pause returns unchanged, with resumed false, and nothing
// is queued or audited. A pause that had already lifted (a payment released
// it, or its date came) is resumed as the scheduled resumer would resume it:
// the store queues the event with that trigger, and resumed is false too.
//
// Its one caller is the operator (handler). The scheduled resumers write
// their own row (triggered_by "schedule", or "payment" for a dunning pause
// a payment released) and do not call this method.
func (s *Service) ResumeCollection(ctx context.Context, tenantID, id string) (domain.Subscription, bool, error) {
	// A period that ended while paused keeps a draft invoice; the resume
	// applies from the period that is running.
	if _, err := s.CloseEndedPeriodFirst(ctx, tenantID, id); err != nil {
		return domain.Subscription{}, false, err
	}
	sub, err := s.store.ClearPauseCollection(ctx, tenantID, id, s.resumeAudit())
	if errors.Is(err, ErrNotPaused) || errors.Is(err, ErrPauseLifted) {
		// Idempotent for the operator: nothing was paused, so nothing is
		// queued or audited for the operator. A lifted pause's resume was
		// queued by the store, with its own trigger.
		sub, err = s.store.Get(ctx, tenantID, id)
		return sub, false, err
	}
	if err != nil {
		return domain.Subscription{}, false, err
	}
	if s.audit != nil {
		_ = s.audit.Log(ctx, tenantID, domain.AuditActionUpdate, "subscription", sub.ID, sub.Code, map[string]any{
			"action":       domain.SubAuditCollectionResumed,
			"customer_id":  sub.CustomerID,
			"triggered_by": "operator",
		})
	}
	return sub, true, nil
}

// ProcessExpiredPauseCollections scans subs whose
// pause_collection_resumes_at has elapsed and resumes each
// (resumeListedPause).
func (s *Service) ProcessExpiredPauseCollections(ctx context.Context, batch int) (int, []error) {
	if batch <= 0 {
		batch = 100
	}
	now := s.clock.Now(ctx)
	expired, err := s.store.ListExpiredPauseCollections(ctx, now, batch)
	if err != nil {
		return 0, []error{fmt.Errorf("list expired pause collections: %w", err)}
	}
	return s.resumeListedPauses(ctx, expired)
}

// resumeListedPause resumes one lifted pause a resumer listed, and reports
// whether it did. The clear is a compare-and-set on the pause as listed (Store.ResumeLiftedPause):
// the "Collection resumed" row and subscription.collection_resumed commit
// with it, triggered_by "schedule" for an operator's timed pause or
// "payment" for a dunning pause, resumed_at the CONTRACTED resumes_at, not
// when the scan ran. When another writer got to the row after the list (a sibling
// leader, the operator, a new pause), the clear misses and the row is
// skipped: that writer announced what it did.
func (s *Service) resumeListedPause(ctx context.Context, sub domain.Subscription) (bool, error) {
	_, err := s.store.ResumeLiftedPause(ctx, sub.TenantID, sub, s.resumeAudit())
	if errors.Is(err, ErrNotPaused) {
		slog.InfoContext(ctx, "pause collection changed since the list — skipping resume announcement", "subscription_id", sub.ID)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resume pause %s: %w", sub.ID, err)
	}
	return true, nil
}

// resumeListedPauses resumes the pauses of one page of the list
// ProcessExpiredPauseCollections reads.
func (s *Service) resumeListedPauses(ctx context.Context, listed []domain.Subscription) (int, []error) {
	var (
		processed int
		batchErrs []error
	)
	for _, sub := range listed {
		ctx := clock.EnsureEffectiveNow(ctx, s.clock) // one instant for this subscription's work; the tick binds none
		ok, err := s.resumeListedPause(ctx, sub)
		if err != nil {
			batchErrs = append(batchErrs, err)
			continue
		}
		if ok {
			processed++
		}
	}
	return processed, batchErrs
}

// resumeAudit writes the "Collection resumed" audit row of a lifted pause
// in the store's clearing transaction. Nil without an audit logger.
func (s *Service) resumeAudit() ResumeAudit {
	if s.audit == nil {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx, cleared domain.Subscription, r PauseResume) error {
		if err := s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "subscription",
			ResourceID:    cleared.ID,
			ResourceLabel: cleared.Code,
			Metadata:      r.auditMetadata(cleared),
		}); err != nil {
			return fmt.Errorf("audit emission: %w", err)
		}
		return nil
	}
}

// ItemThresholdInput is one configured per-item usage cap on a subscription.
// UsageGTE arrives as a JSON string from the wire so meter quantities that
// can be fractional (cached-token ratios, GPU-hours) round-trip without
// float drift. The service parses it into shopspring/decimal before handing
// off to the store.
type ItemThresholdInput struct {
	SubscriptionItemID string `json:"subscription_item_id"`
	UsageGTE           string `json:"usage_gte"`
}

// BillingThresholdsInput is the PATCH body shape for /v1/subscriptions/{id}
// when setting thresholds. AmountGTE is integer cents; ItemThresholds is the
// always-array of per-item caps. Either AmountGTE or ItemThresholds (or both)
// must be set — a body with neither is rejected as no-op.
//
// A threshold fire always keeps the billing period (Stripe's default,
// reset_billing_cycle_anchor=false). reset_billing_cycle was removed on
// 2026-10-23: the handler decodes strictly, so a body that still sends it,
// true or false, is refused with a 422 naming the field.
type BillingThresholdsInput struct {
	AmountGTE      int64                `json:"amount_gte,omitempty"`
	ItemThresholds []ItemThresholdInput `json:"item_thresholds,omitempty"`
}

// SetBillingThresholds writes (amount_gte, item_thresholds) onto
// a subscription. Validates: at least one of amount_gte or item_thresholds is
// supplied (a body with neither is a no-op masquerade); amount_gte > 0 if
// supplied; usage_gte is a decimal string above 0 inside
// domain.QuantityLimits; every
// subscription_item_id in item_thresholds belongs to this subscription;
// duplicate item ids are rejected so the underlying PK doesn't surface as a
// mid-tx integrity error. Multi-currency rejection happens upstream at the
// handler (the only layer with a PlanReader).
//
// Replaces the full set on every call: per-item rows for any item not in the
// new slice are deleted by the store. Idempotent — calling with the same
// input replaces the row's columns and aux rows with the same values.
func (s *Service) SetBillingThresholds(ctx context.Context, tenantID, id string, input BillingThresholdsInput) (domain.Subscription, error) {
	if input.AmountGTE == 0 && len(input.ItemThresholds) == 0 {
		return domain.Subscription{}, errs.Invalid("billing_thresholds",
			"at least one of amount_gte or item_thresholds must be set; to clear use DELETE")
	}
	if input.AmountGTE < 0 {
		return domain.Subscription{}, errs.Invalid("amount_gte", "must be > 0")
	}

	sub, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	if sub.Status == domain.SubscriptionCanceled {
		return domain.Subscription{}, errs.InvalidState(
			fmt.Sprintf("Spend thresholds can't be set on a %s subscription.", sub.Status))
	}

	itemIDs := make(map[string]struct{}, len(sub.Items))
	for _, it := range sub.Items {
		itemIDs[it.ID] = struct{}{}
	}

	parsed := make([]domain.SubscriptionItemThreshold, 0, len(input.ItemThresholds))
	seen := make(map[string]struct{}, len(input.ItemThresholds))
	for i, t := range input.ItemThresholds {
		if t.SubscriptionItemID == "" {
			return domain.Subscription{}, errs.Required(fmt.Sprintf("item_thresholds[%d].subscription_item_id", i))
		}
		if _, dup := seen[t.SubscriptionItemID]; dup {
			return domain.Subscription{}, errs.Invalid("item_thresholds",
				fmt.Sprintf("duplicate subscription_item_id %q", t.SubscriptionItemID))
		}
		seen[t.SubscriptionItemID] = struct{}{}
		if _, ok := itemIDs[t.SubscriptionItemID]; !ok {
			return domain.Subscription{}, errs.Invalid(
				fmt.Sprintf("item_thresholds[%d].subscription_item_id", i),
				fmt.Sprintf("item %q does not belong to this subscription", t.SubscriptionItemID))
		}
		// The column is NUMERIC(38,12) with CHECK usage_gte > 0: a 13th
		// decimal place was rounded away, and 0 or 10^26 failed the write.
		field := fmt.Sprintf("item_thresholds[%d].usage_gte", i)
		usage, err := domain.ParseDecimalString(field, t.UsageGTE)
		if err != nil {
			return domain.Subscription{}, err
		}
		if usage, err = domain.CheckDecimal(field, usage, domain.QuantityLimits); err != nil {
			return domain.Subscription{}, err
		}
		if !usage.IsPositive() {
			return domain.Subscription{}, errs.Invalid(field, field+" must be greater than 0")
		}
		parsed = append(parsed, domain.SubscriptionItemThreshold{
			SubscriptionItemID: t.SubscriptionItemID,
			UsageGTE:           usage,
		})
	}

	return s.store.SetBillingThresholds(ctx, tenantID, id, domain.BillingThresholds{
		AmountGTE:      input.AmountGTE,
		ItemThresholds: parsed,
	})
}

// ClearBillingThresholds removes any threshold configuration on a
// subscription. Idempotent — clearing on a sub that has no threshold returns
// the unchanged subscription.
func (s *Service) ClearBillingThresholds(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.store.ClearBillingThresholds(ctx, tenantID, id)
}

// addReliefMeta stamps a cancel's relief on its audit row: the balance credit
// ("Prorated credit $X") and the unused time the funding invoices had no room
// left for (uncredited_cents, ADR-118 amendment 2026-10-22). The currency is
// the final invoice's, built in the same tx; a cancel with no final invoice
// omits it and the timeline falls back to its default rendering.
func addReliefMeta(meta map[string]any, r domain.Relief, currency string) {
	if r.CreditedCents > 0 {
		meta["prorated_credit_cents"] = r.CreditedCents
	}
	if r.UncreditedCents > 0 {
		meta["uncredited_cents"] = r.UncreditedCents
	}
	if (r.CreditedCents > 0 || r.UncreditedCents > 0) && currency != "" {
		meta["currency"] = currency
	}
}
