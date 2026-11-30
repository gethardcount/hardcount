package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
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
// ErrPeriodMoved means something the plan read changed before the
// transaction, and nothing was written: the caller rolls back and plans
// again. Any other error rolls the change back. After commit the caller runs
// afterCommit (never nil on success: it counts usage the invoice left
// unpriced, which a rolled-back, retried change must not count twice), then
// FinalizeOnCreateInvoice.
type BillWriter func(ctx context.Context, tx *sql.Tx, locked domain.Subscription) (inv domain.Invoice, afterCommit func(), err error)

// Biller is the narrow shape used by Create and Cancel to bill what the
// subscription owes at those moments: the day-1 invoice of a plan billed in
// advance on create (ADR-031), and the final invoice on cancel. Implemented
// by *billing.Engine.
type Biller interface {
	// PlanCancelBill prices a cancel's final invoice (ADR-056), with no
	// transaction open: sub is the row the cancel read, priced as canceled
	// at at. The tax call (a network call for a Stripe Tax tenant) runs
	// here, so no lock waits on it. The writer it returns numbers and
	// inserts the final invoice. It refuses (InvalidState, code
	// unbilled_period) a cancel at or after current_period_end: that period
	// ended unbilled, and no billing run bills a canceled subscription.
	PlanCancelBill(ctx context.Context, sub domain.Subscription, at time.Time) (BillWriter, error)
	// BillOnCreateTx inserts the day-1 in_advance invoice of sub, the row the
	// create just wrote, on the caller's tx (no finalize), issued at sub's
	// started_at. ok=false means there was nothing to bill (a plan billed in
	// arrears, or a zero base fee). Used by create.
	BillOnCreateTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) (domain.Invoice, bool, error)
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
// now, as the operator's writes do; dunning's final cancel passes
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
	//   - the billing run, each subscription its own instant;
	//   - dunning's final cancel, its run's time.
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
	// cancel waits for it; see SetInvoiceGrace.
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
// adapter, etc), so every caller's change gets its row.
// Matches *audit.Logger so SetAuditLogger(auditLogger) wires it.
type AuditLogger interface {
	// LogInTx is the ADR-090 in-tx emission: the audit row rides the
	// caller's transaction (Cancel uses it inside CancelAtomicWithBill so
	// the cancel flip, the final invoice, and the audit row share fate).
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger wires the audit logger whose rows ride a cancel's and a
// billing retry's transactions. Optional — without it those methods skip
// the audit write (test-friendly).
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
// final cancel (CancelForDunning) does not close a period that ended less
// than this long ago: dunning is not the
// operator acting now, so it waits for the grace like the billing run, and
// usage that arrives inside the grace is on the period's invoice. Every other
// subscription write closes the ended period at once. Unset (0) waits for
// nothing.
func (s *Service) SetInvoiceGrace(d time.Duration) {
	s.invoiceGrace = d
}

// InsideInvoiceGraceError is the answer of dunning's final cancel when it
// would close a period still inside its invoice grace. Nothing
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

// readNewPlan reads the plan a create or a plan change puts the subscription
// on, and refuses an archived one: an archived plan takes no new business
// (ADR-067), though it keeps billing the subscriptions already on it. A plan
// that cannot be read is refused as not found, naming plan_id.
func (s *Service) readNewPlan(ctx context.Context, tenantID, planID string) (domain.Plan, error) {
	plan, err := s.plans.GetPlan(ctx, tenantID, planID)
	if err != nil {
		return domain.Plan{}, errs.Invalid("plan_id", fmt.Sprintf("plan %q not found", planID))
	}
	if plan.Status == domain.PlanArchived {
		return domain.Plan{}, errs.InvalidState(fmt.Sprintf("plan %q is archived — unarchive it or pick an active plan", planID))
	}
	return plan, nil
}

// rejectCurrencyMismatch enforces the ADR-100 customer currency pin at every
// write that binds a plan to a subscription (create, plan change). The
// invoice engine labels rule-computed cents with one currency and converts
// nothing, so these must agree:
//
//   - planID, the plan the write binds;
//   - outgoingPlanID on a plan change, the plan the subscription bills in
//     until the change applies;
//   - the customer's billing-profile currency, which labels the invoice
//     first, so a mismatch would relabel plan prices;
//   - the customer's other active subscriptions: a customer is billed in one
//     currency, manual invoices take it too, and a credit pays only invoices
//     in its own currency (ADR-129).
//
// Skipped when PlanReader isn't wired (narrow unit tests), like every guard
// here.
func (s *Service) rejectCurrencyMismatch(ctx context.Context, tenantID, customerID, excludeSubID, planID, outgoingPlanID string) error {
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
		describe = fmt.Sprintf("the subscription's current plan %q (%s)", op.Code, target)
	}
	plan, err := s.plans.GetPlan(ctx, tenantID, planID)
	if err != nil {
		return errs.Invalid("plan_id", fmt.Sprintf("plan %q not found", planID))
	}
	switch cur := strings.ToUpper(strings.TrimSpace(plan.Currency)); {
	case cur == "":
	case target == "":
		target = cur
	case cur != target:
		return errs.InvalidState(fmt.Sprintf(
			"plan %q is in %s but %s is in %s — a subscription bills in one currency; pick a %s plan or use a separate customer",
			plan.Code, cur, describe, target, target))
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
// subscriptions of a customer may bill the same meter. Usage aggregation is
// customer+meter scoped with NO subscription filter (engine.go
// AggregateForBillingPeriodByAgg), so overlapping meter sets would invoice
// the same usage once per subscription — silent double-billing. Migration
// 0026 dropped the one-live-sub-per-customer index deferring to
// "application policy"; this is that policy, scoped to the actual money
// invariant (disjoint-meter subs stay allowed).
//
// planID is the plan the write binds (the plan of a create, the new plan of
// a plan change), already read by the caller. excludeSubID is the
// subscription being changed ("" on Create), so its own plan and pending
// plan do not conflict with the new plan. A subscription that has planID is
// left out: the write answers already_on_plan for it. Skipped when PlanReader
// or PlanMeterReader isn't wired (narrow unit tests), like every guard here.
func (s *Service) rejectMeterOverlap(ctx context.Context, tenantID, customerID, excludeSubID, planID string) error {
	if s.plans == nil || s.planMeters == nil {
		return nil
	}
	meters, err := s.planMeters.PlanMeterIDs(ctx, tenantID, planID)
	if err != nil {
		return fmt.Errorf("read the meters of plan %s: %w", planID, err)
	}
	conflicts, err := s.store.FindMeterConflicts(ctx, tenantID, customerID, excludeSubID, planID, meters)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	return errMeterOverlap(conflicts[0].SubscriptionCode, conflicts[0].MeterID)
}

type CreateInput struct {
	Code        string                         `json:"code"`
	DisplayName string                         `json:"display_name"`
	CustomerID  string                         `json:"customer_id"`
	PlanID      string                         `json:"plan_id"`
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
	if input.PlanID == "" {
		return domain.Subscription{}, errs.Required("plan_id")
	}

	billingTime := input.BillingTime
	if billingTime == "" {
		billingTime = domain.BillingTimeCalendar
	}
	if billingTime != domain.BillingTimeCalendar && billingTime != domain.BillingTimeAnniversary {
		return domain.Subscription{}, errs.Invalid("billing_time", "must be calendar or anniversary")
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

	// The plan's billing interval anchors the first period, and readNewPlan
	// refuses an archived plan (ADR-067). Skipped when PlanReader isn't wired
	// (narrow unit tests): the period is then monthly.
	interval := domain.BillingMonthly
	if s.plans != nil {
		plan, err := s.readNewPlan(ctx, tenantID, input.PlanID)
		if err != nil {
			return domain.Subscription{}, err
		}
		if plan.BillingInterval == "" {
			return domain.Subscription{}, fmt.Errorf("plan %s has no billing interval", plan.ID)
		}
		interval = plan.BillingInterval

		// Double-billing guard: the plan's meters must be disjoint from those
		// of the customer's other active subscriptions. The store checks
		// again on the create's transaction, under the customer-rules lock.
		if err := s.rejectMeterOverlap(ctx, tenantID, input.CustomerID, "", input.PlanID); err != nil {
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
		PlanID:                    input.PlanID,
	}, func(tx *sql.Tx, created domain.Subscription) error {
		// Currency pin (ADR-100): the plan must agree with the profile
		// currency and the customer's other active subscriptions.
		// It runs here, on the create's transaction after the store took
		// the customer-rules lock. Every writer of those inputs (a create,
		// a profile write) holds that lock until it commits, so these reads
		// on other connections see each of them.
		if err := s.rejectCurrencyMismatch(ctx, tenantID, created.CustomerID, created.ID, created.PlanID, ""); err != nil {
			return err
		}
		if s.biller == nil {
			return nil
		}
		inv, ok, billErr := s.biller.BillOnCreateTx(ctx, tx, created)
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

// ---- Plan changes ----

// PlanChangeInput schedules a plan change: the subscription moves to PlanID
// at the end of the current period.
type PlanChangeInput struct {
	PlanID string `json:"plan_id"`
}

// errNotActive refuses a plan change on a subscription that is not active.
func errNotActive(status domain.SubscriptionStatus) error {
	return errs.InvalidState(fmt.Sprintf("The plan can only be changed on an active subscription. This one is %s.", status))
}

// checkPlanChange runs a plan change's checks on reads outside its
// transaction. A change onto an archived plan, a meter another subscription
// bills, another currency or another bill timing is refused now, not at the
// period boundary where it would take effect.
func (s *Service) checkPlanChange(ctx context.Context, tenantID, subscriptionID string, input PlanChangeInput) error {
	if input.PlanID == "" {
		return errs.Required("plan_id")
	}
	sub, err := s.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return err
	}
	if sub.Status != domain.SubscriptionActive {
		return errNotActive(sub.Status)
	}
	if input.PlanID == sub.PlanID {
		return errs.Invalid("plan_id", "new plan is the same as current plan")
	}
	// Skipped when PlanReader isn't wired (narrow unit tests).
	if s.plans == nil {
		return nil
	}
	currentPlan, err := s.plans.GetPlan(ctx, tenantID, sub.PlanID)
	if err != nil {
		return fmt.Errorf("read the subscription's plan %s: %w", sub.PlanID, err)
	}
	// Moving onto an archived plan is new business on a retired price
	// (ADR-067), as on Create.
	newPlan, err := s.readNewPlan(ctx, tenantID, input.PlanID)
	if err != nil {
		return err
	}
	// Double-billing guard: the new plan's meters must be disjoint from those
	// of the customer's other active subscriptions. The subscription itself
	// is excluded: its current plan stops billing when the new one starts.
	if err := s.rejectMeterOverlap(ctx, tenantID, sub.CustomerID, sub.ID, input.PlanID); err != nil {
		return err
	}
	// Currency pin (ADR-100): the new plan must bill in the subscription's
	// currency, the profile's, and that of the customer's other active
	// subscriptions.
	if err := s.rejectCurrencyMismatch(ctx, tenantID, sub.CustomerID, sub.ID, input.PlanID, sub.PlanID); err != nil {
		return err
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
	// subscription on the target plan. A change to another billing interval
	// is allowed: the close that applies it starts the next period on the
	// new plan's interval.
	if currentTiming != newTiming {
		return errs.Invalid("plan_id", fmt.Sprintf(
			"bill_timing change is not supported on plan-swap (current %s, new %s); cancel the subscription and start a new one with the target plan",
			currentTiming, newTiming))
	}
	return nil
}

// SchedulePlanChange schedules the subscription's move to input.PlanID at
// the end of the current period, and returns the subscription as written.
// checkPlanChange runs first, outside the transaction. Then, under the
// subscription row lock (#1270), the meter check runs again, since a
// subscription of the customer created or changed since may bill a meter of
// the new plan, and the write queues subscription.pending_change.scheduled
// in the same transaction. The period's close applies the change
// (ApplyDuePlanChange); a later schedule replaces it.
func (s *Service) SchedulePlanChange(ctx context.Context, tenantID, subscriptionID string, input PlanChangeInput) (domain.Subscription, error) {
	if err := s.checkPlanChange(ctx, tenantID, subscriptionID, input); err != nil {
		return domain.Subscription{}, err
	}
	var res domain.Subscription
	err := s.store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		sub, err := s.store.LockForPlanChangeTx(ctx, tx, tenantID, subscriptionID)
		if err != nil {
			return err
		}
		if sub.Status != domain.SubscriptionActive {
			return errNotActive(sub.Status)
		}
		// Read after the lock, so the change is stamped after any change that
		// committed before it.
		now := s.clock.Now(ctx)
		// The handler closed an ended period before its read
		// (CloseEndedPeriodFirst); the boundary can pass after that.
		if domain.BillingDueAt(sub, now) {
			return errUnbilledPeriod()
		}
		if input.PlanID == sub.PlanID {
			return errs.Invalid("plan_id", "new plan is the same as current plan")
		}
		if err := s.rejectMeterOverlap(ctx, tenantID, sub.CustomerID, sub.ID, input.PlanID); err != nil {
			return err
		}
		// The change takes effect when the period found under the lock ends.
		effectiveAt := now
		if sub.CurrentBillingPeriodEnd != nil {
			effectiveAt = *sub.CurrentBillingPeriodEnd
		}
		updated, err := s.store.SetPendingPlanTx(ctx, tx, tenantID, sub.ID, input.PlanID, effectiveAt)
		if err != nil {
			return err
		}
		// An intent for the next period, not a change to this one. The
		// billing run sends subscription.pending_change.applied when it
		// applies it.
		if err := s.store.EnqueueEventTx(ctx, tx, tenantID, sub.ID, domain.EventSubscriptionPendingChangeScheduled, nil); err != nil {
			return err
		}
		res = updated
		return nil
	})
	return res, err
}

// sameIntervals reports whether two reads of a subscription's billing
// intervals, each in start order (ListPlanIntervals), hold the same rows on
// plan and start. An applied plan change writes a row, so it shows here.
// ends_at is left out: a cancel writes it on its own transaction before it
// compares.
func sameIntervals(a, b []domain.PlanInterval) bool {
	return slices.EqualFunc(a, b, func(x, y domain.PlanInterval) bool {
		return x.PlanID == y.PlanID && x.StartsAt.Equal(y.StartsAt)
	})
}

// collectFinalInvoice runs the post-commit legs of a committed cancel's final
// invoice: FinalizeOnCreateInvoice commits its tax and collects it, credits
// first, then the card (ADR-088). inv is empty when the cancel billed nothing.
//
// If a leg fails here, the tax commit and the collection are each picked up
// by their own sweep (RetryPendingTaxCommit, the auto-charge sweep: the
// invoice was queued for collection when it was created). Its
// invoice.finalized needs none: it committed with the cancel.
func (s *Service) collectFinalInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice) {
	// The cancel has committed, so collection runs to the end even if the
	// caller's context ends now: an API request's timeout or a client
	// disconnect, a dunning tick stopping. Each Stripe call is bounded by the
	// client's own 30s timeout, and shutdown's published budget bounds how
	// long the process waits for this.
	ctx = context.WithoutCancel(ctx)
	if s.biller == nil || inv.ID == "" {
		return
	}
	s.biller.FinalizeOnCreateInvoice(ctx, sub, inv)
}

// CancelPendingPlanChange clears the subscription's scheduled plan change.
// canceled is true only when this call cleared the change. The store then
// queues subscription.pending_change.canceled in the clear's transaction
// (Store.ClearPendingPlan), and the caller writes its audit row.
// Idempotent: with nothing scheduled, or a change another cancel cleared
// first, it returns the unchanged subscription with canceled false, and
// nothing is written or queued.
func (s *Service) CancelPendingPlanChange(ctx context.Context, tenantID, subscriptionID string) (sub domain.Subscription, canceled bool, err error) {
	before, err := s.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	if before.PendingPlanID == "" {
		return before, false, nil
	}
	// A pending change due at a boundary that has passed has taken effect,
	// even if the billing run has not closed the period yet: the close runs
	// first and applies it, and the cancel is then refused rather than
	// reported as a cancel.
	after, err := s.CloseEndedPeriodFirst(ctx, tenantID, subscriptionID)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	if after.PendingPlanID == "" {
		after, err = pendingChangeGone(before, after)
		return after, false, err
	}
	cleared, err := s.store.ClearPendingPlan(ctx, tenantID, subscriptionID)
	if err == nil {
		return cleared, true, nil
	}
	if !errors.Is(err, ErrNoPendingChange) {
		return domain.Subscription{}, false, err
	}
	// Another cancel, or ApplyDuePlanChange, committed between the read
	// above and the clear's lock.
	after, err = s.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	after, err = pendingChangeGone(before, after)
	return after, false, err
}

// pendingChangeGone answers a cancel when before had a change scheduled and
// after, a later read, has none: either the change took effect (after is on
// the scheduled plan) and the cancel is refused, or another cancel cleared
// it and after is returned unchanged.
func pendingChangeGone(before, after domain.Subscription) (domain.Subscription, error) {
	if after.PlanID == before.PendingPlanID {
		return domain.Subscription{}, errs.InvalidState("the pending plan change already took effect when the billing period ended")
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
// period end" would cancel retroactively at the boundary, a plan change would
// be scheduled for a boundary that has passed. So every subscription write runs this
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
// Dunning's final cancel passes INVOICE_GRACE_PERIOD (amendment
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
	if sub.Status == domain.SubscriptionActive && domain.BillingDueAt(sub, s.clock.Now(ctx)) {
		return domain.Subscription{}, errUnbilledPeriod()
	}
	return sub, nil
}

// Cancel cancels the subscription now and returns it. Its final invoice bills
// what was used and not yet billed: usage, and a base fee billed in arrears,
// prorated to the cancel. A base fee billed in advance is kept, and no
// invoice that already exists changes. The cancel's audit row is written in
// its transaction (ADR-090).
//
// It is the operator's cancel: an ended period is closed now, inside its
// invoice grace or not. Dunning cancels through CancelForDunning. A cancel
// that finds an ended period not billed yet closes it as the billing run
// would have: a plan's fee in advance for the period the cancel lands in is
// billed, and kept.
//
// The final invoice is priced before the cancel's transaction (ADR-139).
// When the subscription changes in between twice in a row (its period or its
// plan), the cancel writes nothing and returns ErrPeriodMoved; the handler
// answers 409 concurrent_change. An ended period that an attempt closed
// first stays billed.
func (s *Service) Cancel(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.cancel(ctx, tenantID, id, 0)
}

// CancelForDunning is dunning's cancel final action. It is Cancel, except
// that it does not close a period still inside its invoice grace: it answers
// *InsideInvoiceGraceError and changes nothing, and dunning runs it again
// when the grace ends (ADR-120 amendment 2026-10-22). Dunning's context is
// bound to its instant, so both attempts cancel at that instant; a period
// moved past it answers ErrPeriodMoved, and dunning runs the action again
// later with a new instant.
func (s *Service) CancelForDunning(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.cancel(ctx, tenantID, id, s.invoiceGrace)
}

// cancelAttempts is how many times a cancel plans its bill. The bill is
// priced before the cancel's transaction (ADR-139), and what it read can
// change before that transaction locks the row: a period close, which can
// also apply a scheduled plan change. The cancel then wrote nothing, so it
// plans again from the new row. A second change answers ErrPeriodMoved: a
// subscription two writers keep changing is not this call's to win by
// looping.
const cancelAttempts = 2

// cancel runs cancelOnce up to cancelAttempts times, each on the caller's
// instant (a request's or dunning's), so a second attempt cancels at the
// same instant as the first.
func (s *Service) cancel(ctx context.Context, tenantID, id string, grace time.Duration) (domain.Subscription, error) {
	var err error
	for attempt := 1; attempt <= cancelAttempts; attempt++ {
		var canceled domain.Subscription
		canceled, err = s.cancelOnce(ctx, tenantID, id, grace)
		if !errors.Is(err, ErrPeriodMoved) {
			return canceled, err
		}
		slog.InfoContext(ctx, "cancel: the subscription changed while the cancel was priced; nothing was written",
			"subscription_id", id, "tenant_id", tenantID, "attempt", attempt)
	}
	return domain.Subscription{}, err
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
	intervals []domain.PlanInterval
	write     BillWriter
}

// planCancel reads sub's billing-interval rows and plans the bill of sub
// canceled at at, with no transaction open.
func (s *Service) planCancel(ctx context.Context, tenantID string, sub domain.Subscription, at time.Time) (plannedCancel, error) {
	pc := plannedCancel{sub: sub}
	if s.biller == nil {
		return pc, nil
	}
	intervals, err := s.store.ListPlanIntervals(ctx, tenantID, sub.ID)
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
// the period (ADR-139). Every writer of the plan locks the subscription row
// first, so with the row held writeTx proves the plan too: the billing
// intervals read on tx must match those the bill was priced from
// (sameIntervals), or it answers ErrPeriodMoved and writes nothing. Then it
// runs pc.write.
func (pc plannedCancel) writeTx(ctx context.Context, tx *sql.Tx, store Store, locked domain.Subscription) (domain.Invoice, func(), error) {
	if pc.write == nil {
		return domain.Invoice{}, func() {}, nil
	}
	onTx, err := store.ListPlanIntervalsTx(ctx, tx, locked.ID)
	if err != nil {
		return domain.Invoice{}, nil, fmt.Errorf("read billing intervals on the cancel's transaction: %w", err)
	}
	if !sameIntervals(onTx, pc.intervals) {
		return domain.Invoice{}, nil, ErrPeriodMoved
	}
	return pc.write(ctx, tx, locked)
}

// cancelOnce is one attempt of a cancel: read, plan, then write in one
// transaction. ErrPeriodMoved means nothing was written and the cancel can
// plan again.
func (s *Service) cancelOnce(ctx context.Context, tenantID, id string, grace time.Duration) (domain.Subscription, error) {
	// A cancel can arrive after the period ended and before the billing run
	// closed it. No run bills a canceled subscription, so the ended periods
	// are closed first, through the run's own attempt (period CAS, catch-up
	// over several periods, failure record). The cancel below then lands
	// inside the current period, as if the run had gone first: a plan's fee
	// in advance for that period is billed by the close and kept.
	//
	// The attempt's error is not returned: the engine has logged and saved
	// it, and the final-invoice step below refuses the cancel (code
	// unbilled_period) for as long as a period is left unbilled.
	sub, closed, err := s.closeEndedPeriods(ctx, tenantID, id, grace)
	if err != nil {
		return domain.Subscription{}, err
	}
	if sub.Status == domain.SubscriptionCanceled {
		if closed {
			// A cancel scheduled for the period's end fired when the attempt
			// closed that period, with its own invoice, audit row and event.
			// The subscription is canceled, which is what was asked for.
			return sub, nil
		}
		return domain.Subscription{}, errAlreadyTerminated(sub.Status)
	}

	// The cancel instant is the caller's (a request's or dunning's). Priced
	// from a row whose period starts after it, the final invoice would bill
	// nothing for a period the subscription is already in, while the
	// compare-and-set passes on that row. So that row is not planned. The
	// next attempt, on the same instant, refuses it again, and the cancel
	// answers ErrPeriodMoved (a 409); a new request takes a new instant.
	at := clock.Now(ctx)
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodStart.After(at) {
		return domain.Subscription{}, ErrPeriodMoved
	}

	// The final partial-period invoice (in_arrears prorated base and usage
	// from current_period_start to canceled_at) is priced first, with no
	// transaction open, so the tax call holds no lock (ADR-139). It is
	// written in the cancel's tx (ADR-056), whose first statement is a
	// compare-and-set on the period this plan was priced from. A billing
	// failure then rolls the cancel back: a canceled subscription with an
	// uninvoiced partial period is revenue that no reconciler recovers. That
	// includes a period that ended unbilled (canceled_at at or after
	// current_period_end): the biller refuses it. The write applies no
	// credits; the invoice is collected after commit (collectFinalInvoice).
	plan, err := s.planCancel(ctx, tenantID, sub, at)
	if err != nil {
		return domain.Subscription{}, err
	}
	var finalInv domain.Invoice
	afterBillCommit := func() {}
	canceled, err := s.store.CancelAtomicWithBill(ctx, tenantID, id, SnapshotOf(sub), at, func(tx *sql.Tx, c domain.Subscription) error {
		// Any failure rolls the whole cancel back.
		inv, afterCommit, billErr := plan.writeTx(ctx, tx, s.store, c)
		if billErr != nil {
			return billErr
		}
		finalInv, afterBillCommit = inv, afterCommit
		// ADR-090 in-tx emission. It fires whether or not a biller is wired:
		// audit coverage does not depend on it, and a cancel with no biller
		// still cancels.
		if s.audit == nil {
			return nil
		}
		if auditErr := s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCancel,
			ResourceType:  "subscription",
			ResourceID:    c.ID,
			ResourceLabel: c.Code,
			Metadata: map[string]any{
				"customer_id": c.CustomerID,
				"plan_id":     c.PlanID,
				"canceled_by": cancelActorLabel(ctx),
			},
		}); auditErr != nil {
			return fmt.Errorf("audit emission: %w", auditErr)
		}
		return nil
	})
	if err != nil {
		return domain.Subscription{}, err
	}
	afterBillCommit()

	// Post-commit legs; Stripe calls must never ride a DB tx. The final
	// invoice is durable and atomic with the cancel.
	s.collectFinalInvoice(ctx, canceled, finalInv)
	return canceled, nil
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
