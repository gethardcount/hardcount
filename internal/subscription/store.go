package subscription

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// SubPlanCurrency is one subscription code and its plan's currency, a row of
// CustomerSubPlanCurrencies. The customer currency pin (ADR-100) uses these
// rows to keep a customer's live billing in one currency.
type SubPlanCurrency struct {
	SubCode  string
	Currency string
}

// ErrNoScheduledCancel is returned by ClearScheduledCancellation when the row
// exists but has no cancel scheduled: the clear changed nothing, so
// subscription.cancel_cleared must not be sent.
var ErrNoScheduledCancel = errors.New("subscription: no cancel is scheduled")

// ErrNoPendingChange is returned by ClearPendingPlan when the subscription
// has no plan change scheduled under its row lock: another ClearPendingPlan
// cleared it, or ApplyDuePlanChange made it the subscription's plan. The
// clear changed nothing, so subscription.pending_change.canceled must not be
// sent, and no audit row is written.
var ErrNoPendingChange = errors.New("subscription: no plan change is scheduled")

// AppliedPlanChange is what ApplyDuePlanChange committed.
type AppliedPlanChange struct {
	// Subscription is the subscription as ApplyDuePlanChange's transaction
	// read it after its write: the plan the period close bills.
	Subscription domain.Subscription
	// OldPlanID is the plan the subscription left, read under its row lock.
	// Empty when no change was due, as when it was canceled first.
	OldPlanID string
}

// PeriodSnapshot is the period state a writer derived its inputs from — the
// status, period start and next_billing_at it read before building an
// invoice or computing a new period. Every period-closing write proves it in
// the WHERE of its FIRST statement (ADR-115), so two writers planning from
// the same period can never both commit.
type PeriodSnapshot struct {
	Start  *time.Time // current_billing_period_start
	Next   *time.Time // next_billing_at
	Status domain.SubscriptionStatus
}

// SnapshotOf captures the period snapshot of the row a caller read.
func SnapshotOf(sub domain.Subscription) PeriodSnapshot {
	return PeriodSnapshot{Start: sub.CurrentBillingPeriodStart, Next: sub.NextBillingAt, Status: sub.Status}
}

// ErrPeriodMoved says the subscription changed after the caller read it, so
// what the caller planned is stale. The caller wrote nothing: it rolls back
// and reads again. It is returned when:
//   - the row's period or status no longer matches the caller's
//     PeriodSnapshot: another writer (a period close, a cancel) committed
//     first;
//   - a cancel finds the plan or billing intervals changed since it priced
//     its final invoice;
//   - a cancel finds the period now starts after the cancel's instant.
//
// The guard is the PeriodSnapshot match, not a check that the period only
// moves forward (ADR-115).
var ErrPeriodMoved = errors.New("subscription: billing period moved under the caller's snapshot")

// BillingFailureWrite is one failed billing attempt for
// PostgresStore.RecordBillingFailure to save. Each saved write adds one to
// the subscription's attempt count (ADR-119).
type BillingFailureWrite struct {
	// DueSeen is domain.DueInstant of the row the failing attempt planned
	// from. The write lands only while the row's due instant still equals it.
	DueSeen time.Time
	// ObservedAttempts is the count that row carried for DueSeen (0 when it
	// carried no live record). The write lands only while it is unchanged.
	ObservedAttempts int
	// Attempts is the new count, ObservedAttempts + 1.
	Attempts int
	FailedAt time.Time
	// NextAttemptAt nil parks the subscription: no billing run retries it
	// until an operator retries billing or its due instant moves.
	NextAttemptAt *time.Time
	LastError     string
}

type Store interface {
	// ClearBillingFailure removes a subscription's live billing-failure
	// record for the operator retry and runs inTx (the audit row) on the same
	// transaction. InvalidState with code billing_not_failing when there is
	// no live record; inTx is then not called.
	ClearBillingFailure(ctx context.Context, tenantID, id string, inTx func(tx *sql.Tx, cleared domain.BillingFailure) error) (domain.BillingFailure, error)

	// CustomerSubPlanCurrencies returns the distinct plan currencies of the
	// customer's active subscriptions, pending plan changes included, leaving
	// out excludeSubID ("" leaves out none). The customer currency pin
	// (ADR-100) uses it to keep one customer's billing in one currency.
	CustomerSubPlanCurrencies(ctx context.Context, tenantID, customerID, excludeSubID string) ([]SubPlanCurrency, error)
	// CustomerSubPlanCurrenciesTx is CustomerSubPlanCurrencies on the caller's
	// transaction.
	CustomerSubPlanCurrenciesTx(ctx context.Context, tx *sql.Tx, customerID, excludeSubID string) ([]SubPlanCurrency, error)
	// CreateWithBill inserts the subscription and runs billFn in the same
	// transaction. billFn inserts the day-1 in_advance invoice; it may be
	// nil. A billing failure rolls the create back. No later run bills that
	// first period's base fee: the cycle scheduler skips the in_advance
	// period that just elapsed, so a lost day-1 invoice is revenue lost for
	// good.
	//
	// The transaction takes the customer-rules lock
	// (postgres.LockCustomerRulesTx) before the insert, and refuses an
	// archived customer (InvalidState), one RLS does not show (NotFound), or
	// one with another active subscription on the plan (already_on_plan).
	// billFn runs under that lock, so Service.Create runs its currency check
	// there too.
	CreateWithBill(ctx context.Context, tenantID string, s domain.Subscription, billFn func(tx *sql.Tx, created domain.Subscription) error) (domain.Subscription, error)

	Get(ctx context.Context, tenantID, id string) (domain.Subscription, error)
	List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error)

	// ClosePeriodTx moves the subscription to its next period. One UPDATE
	// locks the row and sets the period boundaries and next_billing_at, only
	// while the row still holds `expected` (status, period start,
	// next_billing_at). It is the one statement that moves a subscription's
	// period (ADR-115). The period close runs it as the first statement of
	// its tx, so nothing planned from a stale snapshot can commit.
	// No row matched: ErrPeriodMoved, or ErrNotFound if the row is gone.
	ClosePeriodTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected PeriodSnapshot, periodStart, periodEnd, nextBillingAt time.Time) error

	// CancelAtomicWithBill cancels the subscription at `at` and runs billFn
	// in the same transaction. billFn inserts the final invoice, planned
	// before this call; it may be nil. A billing failure rolls the cancel
	// back. Otherwise a canceled subscription would keep a partial period
	// that is never invoiced: nothing else bills it later.
	//
	// Its first statement is an UPDATE that matches only an active row that
	// still holds `expected` (status, period start, next_billing_at), the
	// row the caller planned the bill from (ADR-115, ADR-139). When it
	// matches no row:
	//   - the row is gone: ErrNotFound;
	//   - the row is canceled: InvalidState "already terminated";
	//   - the period or status moved: ErrPeriodMoved. Nothing was written,
	//     and the caller plans again.
	//
	// It then ends the subscription's open billing_intervals row (the one
	// with no ends_at, ADR-101) at `at`, no later than the period end, before
	// billFn runs.
	//
	// Every cancel writer (this and the period close's
	// FireScheduledCancellationTx) stores and returns the canceled row
	// with no cancel schedule and no pending plan change
	// (retireLiveOnlyStateTx).
	CancelAtomicWithBill(ctx context.Context, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error)

	// ListPlanIntervals reads the subscription's full billing-interval
	// history in a transaction of its own; ListPlanIntervalsTx reads it on
	// the caller's. A cancel reads it before it plans and again on its
	// transaction, and requires the same rows (ADR-139).
	ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error)
	ListPlanIntervalsTx(ctx context.Context, tx *sql.Tx, subscriptionID string) ([]domain.PlanInterval, error)

	// ScheduleCancellation sets cancel_at_period_end on an active row: the
	// close of the current period cancels it. A row that is no longer active
	// returns InvalidState (409).
	ScheduleCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error)

	// ClearScheduledCancellation clears cancel_at_period_end. A row without
	// it returns ErrNoScheduledCancel and is not written.
	ClearScheduledCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error)

	// LockForPlanChangeTx locks the subscription row FOR NO KEY UPDATE on
	// the caller's tx and returns it as that select read it, then takes
	// postgres.LockCustomerRulesTx for the row's customer. Every writer of
	// the plan or the period takes the row lock first, so the row holds every
	// change committed before it, and a later change waits for the tx. The
	// customer-rules lock orders this tx with the customer's other
	// subscription writers, so the meter check after it sees them all.
	// ErrNotFound when the row is gone.
	//
	// The currency pin (rejectCurrencyMismatch) runs before the transaction
	// and is not checked again here. It cannot go stale: while this
	// subscription is active, a create or a billing-profile change in
	// another currency is refused under the same lock, and the plan change
	// reads the subscription's status again under the row lock.
	LockForPlanChangeTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID string) (domain.Subscription, error)

	// WithTenantTx runs fn in one tenant-scoped transaction: commit when fn
	// returns nil, rollback otherwise. A plan change runs here, so it takes
	// the lock and runs its checks under it.
	WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error

	// SetPendingPlanTx schedules a plan change on the subscription, on the
	// caller's tx, which already holds the row (LockForPlanChangeTx), and
	// returns the row as written. After the write it refuses another active
	// subscription of the customer on the plan (already_on_plan), and checks
	// again that the pending plan has the current plan's billing timing
	// (refuseTimingChangeTx) and prices no meter that another active
	// subscription of the customer already bills (refuseMeterOverlapTx).
	SetPendingPlanTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID, pendingPlanID string, effectiveAt time.Time) (domain.Subscription, error)

	// ClearPendingPlan cancels the subscription's scheduled plan change and
	// queues subscription.pending_change.canceled in the same transaction. A
	// subscription with no change scheduled under its row lock returns
	// ErrNoPendingChange and is not written.
	ClearPendingPlan(ctx context.Context, tenantID, subscriptionID string) (domain.Subscription, error)

	// EnqueueEventTx queues eventType for the subscription on the caller's
	// tx, carrying the subscription as tx reads it, and extra beside it
	// (ADR-040, ADR-131). A plan change calls it after its last write to the
	// subscription, so the event commits or rolls back with the change. An
	// error fails the change.
	EnqueueEventTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID, eventType string, extra map[string]any) error

	// FindMeterConflicts returns, for each meter in meterIDs, the active
	// subscriptions of the customer other than excludeSubID ("" for a
	// create) whose plan_id or pending_plan_id bills that meter. It backs the
	// double-billing guard: usage is summed per customer and meter with no
	// subscription filter, so two active subscriptions on one meter would
	// each invoice the same usage. It leaves out a subscription that has
	// planID as its plan or pending plan.
	FindMeterConflicts(ctx context.Context, tenantID, customerID, excludeSubID, planID string, meterIDs []string) ([]MeterConflict, error)
}

// MeterConflict names one meter that a live subscription of the customer
// already bills. Returned by FindMeterConflicts for the double-billing guard.
type MeterConflict struct {
	MeterID          string
	SubscriptionID   string
	SubscriptionCode string
}

// ListBillingFailing is the one value of ListFilter.Billing and of the
// ?billing= query parameter on GET /v1/subscriptions.
const ListBillingFailing = "failing"

type ListFilter struct {
	TenantID   string
	CustomerID string
	PlanID     string // The subscription's plan
	Status     string
	// Billing "failing" keeps only subscriptions with a live billing-failure
	// record (ADR-119): those waiting for their next attempt, and parked ones
	// that no billing run retries until an operator does. Empty = no filter.
	// The handler rejects any other value.
	Billing string
	// Search filters by display_name OR code, case-insensitive
	// substring (ILIKE, metacharacters escaped). Empty = no filter.
	// Backs the dashboard list search box and the command palette.
	Search string
	Limit  int
	Offset int
	// Sort: column from a closed allow-list (validated in store).
	// Empty defaults to created_at.
	Sort string
	// SortDir: "asc" or "desc". Empty defaults to desc.
	SortDir string
}
