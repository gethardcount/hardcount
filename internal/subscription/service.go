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

// CustomerReader fetches a customer by id, in the caller's tenant and mode
// (live or test). Create uses it to confirm the customer is the caller's and
// is not archived. Implemented by *customer.PostgresStore.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

// BillWriter writes, on the caller's transaction, a bill planned before that
// transaction opened (ADR-139). locked is the row the transaction's
// compare-and-set on the PeriodSnapshot returned. It returns:
//   - inv, empty when there is nothing to bill;
//   - afterCommit, never nil on success. It counts the usage the invoice
//     left unpriced. The caller runs it after commit, then
//     FinalizeOnCreateInvoice, so a change that rolls back and is retried
//     does not count that usage twice;
//   - err. ErrPeriodMoved means something the plan read changed before the
//     transaction, and nothing was written: the caller rolls back and plans
//     again. Any other error rolls the change back.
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
// run makes: a compare-and-set on the PeriodSnapshot it read, catch-up over
// several ended periods, and the billing-failure record. It is the billing
// step of:
//   - the operator's retry-billing action (ADR-119);
//   - closeEndedPeriods, which every subscription write runs first.
//
// It is its own one-method interface, not a method on Biller, so the fakes of
// Biller do not all grow. Implemented by *billing.Engine.
//
// grace is the invoice grace the attempt waits for (ADR-120): a due instant
// counts only once grace has passed after it.
//   - 0 bills every ended period now. The operator's writes pass 0.
//   - Dunning's final cancel passes INVOICE_GRACE_PERIOD. When several
//     periods have ended, it bills those past their grace and leaves the
//     newest one until its grace has passed.
type DueBiller interface {
	BillDue(ctx context.Context, tenantID, subscriptionID string, grace time.Duration) (invoicesGenerated int, err error)
}

type Service struct {
	store Store
	// clock is the server's clock: the router's clk, the one the engine
	// bills by. Each entry point binds one time on ctx for its action, and
	// every clock read in that action returns it:
	//   - a request: the API (api.bindRequestTime) reads the server's clock
	//     once;
	//   - the billing run: each subscription gets its own instant;
	//   - dunning's final cancel: its run's time.
	// Without one bound time, two reads in one action could differ, and a
	// timestamp the store writes could fall on another time than the action's.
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
	// audit writes the audit rows of a cancel and a billing retry; the
	// handler writes those of the operator's other writes. Every subscription
	// event is queued in its write's transaction by the store
	// (PostgresStore.SetOutboxEnqueuer); the handler sends none.
	audit AuditLogger
}

// AuditLogger is the narrow audit-write interface the service uses to
// record state-changing operations that are reachable from multiple
// callers (operator-driven via Handler + system-driven via the dunning
// adapter, etc), so every caller's change gets its row.
// Matches *audit.Logger so SetAuditLogger(auditLogger) wires it.
type AuditLogger interface {
	// LogInTx writes the audit row on the caller's transaction (ADR-090).
	// Cancel calls it inside CancelAtomicWithBill, so the status change to
	// canceled, the final invoice and the audit row commit or roll back
	// together.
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
// to refuse a customer outside the caller's tenant and mode (live or test),
// or an archived one. When unwired (narrow unit tests), neither of the
// service's checks runs; the store's createInTx still refuses both.
// Production wires the real customer store via wire.go.
func (s *Service) SetCustomerReader(r CustomerReader) {
	s.customers = r
}

// ProfileCurrencyReader reads a customer's billing profile, for the currency
// pin (ADR-100). An invoice takes the profile's currency when it has one,
// else the plan's, and converts nothing, so a new plan must bill in the
// profile's currency. Nil-safe like the other readers here; production wires
// the customer store via wire.go.
type ProfileCurrencyReader interface {
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

func (s *Service) SetProfileReader(r ProfileCurrencyReader) {
	s.profiles = r
}

// SetPlanReader wires the plan reader. With it, Create reads the plan's
// billing interval; Create and plan changes refuse an archived plan and run
// the currency pin and the meter-overlap check; plan changes also run the
// bill-timing check; the timeline names plans. Unwired (narrow unit tests),
// the service skips all of those (the store's own meter check still runs)
// and the first period is monthly. Production wires the pricing store via
// wire.go.
func (s *Service) SetPlanReader(r PlanReader) {
	s.plans = r
}

// SetPlanMeterReader wires the plan meter read the overlap guard uses.
func (s *Service) SetPlanMeterReader(r PlanMeterReader) {
	s.planMeters = r
}

// SetBiller wires the billing engine that writes the day-1 invoice of a plan
// billed in advance (ADR-031) and a cancel's final invoice. Without it,
// Create bills nothing on day 1, so that first period's base fee is never
// billed (the period close bills the next period in advance), and Cancel
// writes no final invoice. Production wires *billing.Engine via wire.go;
// only unit tests that do not bill leave it unwired.
func (s *Service) SetBiller(b Biller) {
	s.biller = b
}

// SetDueBiller wires the engine for RetryBilling and for Cancel's bill of an
// ended period. Without it a retry still clears the failure record, and the
// next billing run attempts the subscription; a cancel after the period end is
// refused until that run has billed the period.
func (s *Service) SetDueBiller(b DueBiller) {
	s.dueBiller = b
}

// SetInvoiceGrace sets INVOICE_GRACE_PERIOD (ADR-120), the same value the
// billing engine's runs wait for (billing.Engine.SetInvoiceGrace). Only
// dunning's final cancel (CancelForDunning) waits for it: it does not close a
// period that ended less than this long ago. Dunning is not the operator
// acting now, so it waits like the billing run, and usage that arrives inside
// the grace is on the period's invoice. Every other subscription write closes
// the ended period at once. Unset (0) waits for nothing.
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

// tenantLocation returns the tenant's billing timezone (ADR-077), or UTC when
// the setting is empty. A settings read failure or a zone that does not load
// is an error, never UTC. The zone sets the stored period boundaries and the
// anchor day that every later period close bills from, so a guessed zone
// would store a boundary hours off the tenant's day.
// billing.Engine.tenantLocation keeps the same rule.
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
		// Read the outgoing plan's currency. A read error fails the check,
		// so that currency is never left out of it.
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

// rejectMeterOverlap refuses a write that would let two live (active)
// subscriptions of a customer bill the same meter. Usage is aggregated per
// customer and meter, with no subscription filter (billing's engine.go,
// AggregateForBillingPeriodByAgg). Overlapping meter sets would invoice the
// same usage once per subscription, with no error.
//
// No database index limits a customer to one live subscription, so this check
// is the rule. It refuses only the overlap that bills twice: subscriptions on
// disjoint meters stay allowed.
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
// in-advance period. The caller binds one instant on ctx first (the API does,
// for the create route). Create reads every time from ctx, so all its writes
// share that instant.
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
			// Not found in the caller's tenant and mode (live or test) is not
			// found. The foreign key on customer_id would not refuse it:
			// foreign-key checks skip row-level security. The store's
			// createInTx reads the customer again under row-level security.
			return domain.Subscription{}, errs.NotFound("customer")
		}
		if err != nil {
			// Fail on a read error, so it cannot skip the archived-customer
			// check below.
			return domain.Subscription{}, fmt.Errorf("get customer: %w", err)
		}
		// Archived customer = no new subscriptions (ADR-067). The store
		// refuses it again under the customer-rules lock (createInTx), which
		// closes the race with an archive; this check answers first, before
		// the plan reads and the meter check.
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
		// again on the create's transaction, under the customer-rules lock
		// (postgres.LockCustomerRulesTx).
		if err := s.rejectMeterOverlap(ctx, tenantID, input.CustomerID, "", input.PlanID); err != nil {
			return domain.Subscription{}, err
		}
	}

	now := s.clock.Now(ctx)

	// Read the tenant's billing timezone (ADR-077) once, for the first
	// period's dates below. Both ends of the period fall at 00:00 in that
	// zone, as in Chargebee and Lago, so the "Period: <start> - <end>" the UI
	// shows is the span proration prices. Without it, a subscription created
	// at 14:00 on May 1 is billed for 30/31 days while the UI shows May 1 to
	// Jun 1 (service_test.go TestPeriod_DayGradeSnap). Every subscription of
	// a tenant bills in this one zone (default UTC), and it is not stored on
	// the subscription: no peer bills each subscription in its own zone
	// (ADR-077 replaced the per-subscription zone of ADR-074).
	loc, err := s.tenantLocation(ctx, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}

	periodStart, periodEnd, billingAnchorDay := firstPeriodFromStart(now, billingTime, interval, loc)

	// Insert the subscription and, for a plan billed in advance, its day-1
	// invoice for the first period's base fee (ADR-031), in one transaction
	// (ADR-056). A billing failure then rolls the whole create back, and no
	// active subscription is left without its first invoice. Nothing bills
	// that invoice later: the period close bills the upcoming period's fee in
	// advance and skips the period that just ended. The external steps (tax
	// commit, auto-charge) run after commit, in FinalizeOnCreateInvoice.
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
		// currency and the customer's other active subscriptions. It runs
		// on the create's transaction, after the store took the
		// customer-rules lock. Every writer of those inputs (a create, a
		// billing-profile write) holds that lock until it commits. So these
		// reads, on other connections, see every such write.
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

	// After commit, run the invoice's external steps (tax commit,
	// auto-charge): Stripe calls never run inside a database transaction. The
	// invoice committed with the subscription. If a step fails here, a
	// background job retries it: RetryPendingTaxCommit for the tax commit,
	// the auto-charge sweep for the charge.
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
	// Read the new plan, refusing an archived one as Create does: a move onto
	// it would start new billing on a retired price (ADR-067).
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
	// Treat an unset bill timing on either plan as in_arrears. Plans made
	// before ADR-031 have none, and the engine defaults the same way.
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
		return errTimingChange(currentTiming, newTiming)
	}
	return nil
}

// errTimingChange refuses a plan change onto a plan with another bill timing.
func errTimingChange(current, next domain.BillTiming) error {
	return errs.Invalid("plan_id", fmt.Sprintf(
		"bill_timing change is not supported on plan-swap (current %s, new %s); cancel the subscription and start a new one with the target plan",
		current, next))
}

// SchedulePlanChange schedules the subscription's move to input.PlanID at
// the end of the current period, and returns the subscription as written.
// checkPlanChange runs first, outside the transaction. Then, under the
// subscription row lock (#1270), the checks that another write can change
// since run again: the meter check here, the rest with the write
// (SetPendingPlanTx). The write queues subscription.pending_change.scheduled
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
		// Refuse with unbilled_period if a period is due at now. The handler
		// closed any ended period before its read (CloseEndedPeriodFirst),
		// but the boundary can pass after that.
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
		// Queue subscription.pending_change.scheduled in this transaction.
		// The change is for the next period and leaves this one as it is.
		// The billing run sends subscription.pending_change.applied when it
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

// collectFinalInvoice runs the after-commit steps of a committed cancel's
// final invoice: FinalizeOnCreateInvoice commits its tax and collects it,
// credits first, then the card (ADR-088). inv is empty when the cancel billed
// nothing.
//
// If a step fails here, its own sweep picks it up: RetryPendingTaxCommit for
// the tax commit, the auto-charge sweep for the collection (the invoice was
// queued for collection when it was created). The invoice's
// invoice.finalized event needs no sweep: it committed with the cancel.
func (s *Service) collectFinalInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice) {
	// The cancel has committed, so collection runs to the end even if the
	// caller's context ends now: an API request's timeout or a client
	// disconnect, a dunning tick stopping. Each Stripe call is bounded by the
	// client's own 30s timeout, and the published shutdown budget
	// (cmd/hardcount/main.go) bounds how long the process waits for this.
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
	// Close an ended period first. A pending change due at a boundary that
	// has passed has taken effect, even if the billing run has not closed the
	// period yet. The close applies it, and the cancel is then refused rather
	// than reported as a cancel.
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
	// No change was left to clear: another cancel, or ApplyDuePlanChange,
	// committed between the read above and ClearPendingPlan's row lock. Read
	// the row again to tell which.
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

// cancelActorLabel returns who canceled, as the "canceled by" label the
// timeline shows (ADR-090 D16):
//   - the origin set by WithCancelOrigin (the dunning adapter sets
//     "dunning"), which wins over a request identity on ctx;
//   - "operator" for a dashboard session or an API key;
//   - "customer" for a customer actor;
//   - "system" otherwise, for a background cancel.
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

// closeEndedPeriods bills the ended periods of an active subscription that
// the billing run has not closed yet. Every subscription write runs it first,
// so the write acts on the period that is running, as if the billing run had
// gone first.
//
// The billing run closes a period on its first tick after the boundary plus
// INVOICE_GRACE_PERIOD (default 1h, up to 72h; the tick is hourly, 5 minutes
// in local), longer after downtime or a failed attempt. Until then the row
// still describes the ended period, and a write in that gap would act on it:
//   - a cancel scheduled "at period end" would cancel retroactively at the
//     boundary;
//   - a plan change would be scheduled for a boundary that has passed.
//
// The close is the billing run's own attempt (DueBiller.BillDue): a
// compare-and-set on the PeriodSnapshot, catch-up over several periods and
// the failure record (ADR-119). Its error is logged here, not returned. The
// engine has already logged and saved it, and the caller learns the outcome
// from the returned row (still due or not).
//
// grace is the invoice grace the close waits for (ADR-120):
//   - The operator's writes pass 0: the operator is acting now, so the ended
//     period closes now.
//   - Dunning's final cancel passes INVOICE_GRACE_PERIOD. Periods past their
//     grace are closed. A period still inside it is left open and answered
//     with *InsideInvoiceGraceError, so the action runs when the grace ends,
//     and usage that arrives inside the grace is on the invoice.
//
// BillDue closes no period inside its grace, and the check after it reads the
// row at the same now. So no period inside its grace is closed, however the
// boundary and this call interleave.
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
	// Bill the ended periods, log a failure, and read the row again. BillDue
	// leaves a period inside its grace open, so one check of the row read
	// after it (insideInvoiceGrace) catches every such period.
	if _, billErr := s.dueBiller.BillDue(ctx, tenantID, id, grace); billErr != nil {
		slog.WarnContext(ctx, "billing the ended period before a subscription write failed",
			"subscription_id", id, "tenant_id", tenantID, "error", billErr)
	}
	sub, err = s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, true, err
	}
	if insideInvoiceGrace(sub, now, grace) {
		// The newest period is still inside its grace: answer
		// *InsideInvoiceGraceError. The periods before it, past their grace,
		// were closed above (none, or several on a catch-up).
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

// CloseEndedPeriodFirst bills an ended period of the subscription and returns
// the row after it (see closeEndedPeriods). Every subscription write other
// than Cancel runs it before it reads the subscription it plans from. A plan
// change calls it before it reads the period it schedules for.
//
// When the close could not bill, the write is refused with unbilled_period
// rather than acting on the ended period. That is when billing fails, or when
// a saved billing failure is waiting for its next attempt or is parked (no
// automatic retry). Retry-billing is the operator's way out.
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
// The final invoice is priced before the cancel's transaction (ADR-139). If
// the subscription's period or plan changes in between, the cancel prices
// again once (cancelAttempts). If it changes again, the cancel writes nothing
// and returns ErrPeriodMoved, and the handler answers 409 concurrent_change.
// An ended period that an attempt closed first stays billed.
func (s *Service) Cancel(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.cancel(ctx, tenantID, id, 0)
}

// CancelForDunning is dunning's cancel final action. It is Cancel, except
// that it does not close a period still inside its invoice grace: it answers
// *InsideInvoiceGraceError and changes nothing, and dunning runs it again
// when the grace ends (ADR-120 amendment). Dunning binds one instant on ctx,
// so both cancel attempts (cancelAttempts) cancel at that instant. If the
// period has moved past it, the cancel answers ErrPeriodMoved, and dunning
// runs the action again later with a new instant.
func (s *Service) CancelForDunning(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.cancel(ctx, tenantID, id, s.invoiceGrace)
}

// cancelAttempts is how many times a cancel plans its bill. The bill is
// priced before the cancel's transaction (ADR-139). What it read can change
// before that transaction locks the row: a period close, which can also apply
// a scheduled plan change. The cancel then wrote nothing, so it plans again
// from the new row. A second change answers ErrPeriodMoved: when other
// writers keep changing the subscription, the cancel does not loop to win.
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
// CancelAtomicWithBill gives the same answer when its compare-and-set on the
// PeriodSnapshot finds the row already canceled.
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

// writeTx runs pc.write on the cancel's transaction, after the transaction's
// compare-and-set on the PeriodSnapshot proved the period. First it proves
// the plan (ADR-139): the billing intervals read on tx must match those the
// bill was priced from (sameIntervals), or it answers ErrPeriodMoved and
// writes nothing. The compare-and-set holds the subscription row, and every
// writer of the plan locks that row first, so the read on tx sees every plan
// change.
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
	// Close the ended periods first, through the billing run's own attempt
	// (closeEndedPeriods). A cancel can arrive after a period ended and
	// before the billing run closed it, and no run bills a canceled
	// subscription. The cancel below then lands inside the current period, as
	// if the run had gone first: a plan's fee in advance for that period is
	// billed by the close and kept.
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

	// Refuse with ErrPeriodMoved a row whose period starts after the cancel
	// instant. clock.Now(ctx) is the instant the caller bound on ctx (a
	// request's or dunning's). Priced from such a row, the final invoice
	// would bill nothing for a period the subscription is already in, and the
	// compare-and-set would still pass. The next attempt, on the same
	// instant, refuses it again, so the cancel answers ErrPeriodMoved (a
	// 409). A new request takes a new instant.
	at := clock.Now(ctx)
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodStart.After(at) {
		return domain.Subscription{}, ErrPeriodMoved
	}

	// Price the final partial-period invoice first, with no transaction
	// open, so the tax call holds no lock (ADR-139). It bills the in_arrears
	// prorated base fee and usage from current_period_start to canceled_at.
	// It is written in the cancel's transaction (ADR-056), whose first
	// statement is a compare-and-set on the PeriodSnapshot it was priced
	// from. A billing failure then rolls the cancel back: no background job
	// bills a canceled subscription's uninvoiced partial period later. The
	// biller also refuses a period that ended unbilled (canceled_at at or
	// after current_period_end). The write applies no credits; the invoice is
	// collected after commit (collectFinalInvoice).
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
		// Write the cancel's audit row on this transaction (ADR-090),
		// whether or not a biller is wired: a cancel with no biller still
		// cancels, and still gets its row. Skipped when no audit logger is
		// wired.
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

	// Collect the final invoice after commit: Stripe calls never run inside
	// a database transaction. The invoice committed with the cancel.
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

// RetryBilling bills a subscription whose billing is failing or parked
// (ADR-119): POST /v1/subscriptions/{id}/retry-billing. Parked means the
// billing run no longer retries it on its own.
//
// It clears the saved failure record and writes the audit row in one
// transaction, then bills the subscription inline with the same attempt the
// billing run makes. It clears first, then attempts, for three reasons:
//   - the audit row shares a transaction with a real state change;
//   - repeated clicks can never park a subscription, because each one starts
//     the attempt count again;
//   - the attempt needs no special path past the billing-failure gate, which
//     skips a subscription whose saved failure is waiting or parked.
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
// subscription is simply due and healthy, and the next billing run attempts
// it.
func (s *Service) RetryBilling(ctx context.Context, tenantID, id string) (RetryBillingResult, error) {
	sub, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return RetryBillingResult{}, err
	}

	if _, err := s.store.ClearBillingFailure(ctx, tenantID, id, func(tx *sql.Tx, cleared domain.BillingFailure) error {
		if s.audit == nil {
			return nil
		}
		// Write the audit row on the clear's transaction (ADR-090). The
		// clear and its audit row commit or roll back together: no record
		// is cleared without its row, and no row describes a clear that
		// rolled back.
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

	// Bill once, after commit, on the request ctx. The engine saves a failed
	// attempt in the failure record, adding to its attempt count, and logs
	// every failure, including its own reads. The error is not returned to
	// the operator (see above); the outcome is read from the row read again
	// below.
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
		// Log the one failure no saved record shows: the attempt failed and
		// saved no failure record.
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
	// Close an ended period first, so the cancel lands at the end of the
	// period that is running. In the gap after a boundary the row still holds
	// the ended period, and a flag set there would cancel retroactively at
	// that boundary.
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
