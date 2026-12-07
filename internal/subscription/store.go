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

	// CreateWithCheck inserts the subscription and runs check in the same
	// transaction; check may be nil. An error from check rolls the create
	// back.
	//
	// The transaction takes the customer-rules lock
	// (postgres.LockCustomerRulesTx) before the insert, and refuses an
	// archived customer (InvalidState), one RLS does not show (NotFound), or
	// one with an active subscription already (AlreadyExists, code
	// customer_has_plan). check runs under that lock, so Service.Create runs
	// its currency check there.
	CreateWithCheck(ctx context.Context, tenantID string, s domain.Subscription, check func(tx *sql.Tx, created domain.Subscription) error) (domain.Subscription, error)

	// CreateForNewCustomerTx puts a customer created on tx on sub.PlanID, or
	// on the default plan of tx's mode when sub.PlanID is empty. The record
	// takes the plan's name, and its id as its code. found is false, and
	// nothing is written, when no plan is named and the mode has no default.
	// A named plan this account does not have in this mode is refused as
	// invalid (plan_id), and an archived one as invalid state.
	CreateForNewCustomerTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (created domain.Subscription, found bool, err error)

	// CreateTx inserts the subscription and opens its billing interval on
	// tx, and queues subscription.created. It takes the customer-rules lock
	// first (taken again, it does not wait), and refuses as CreateWithCheck
	// does. A record with no code takes its id as its code.
	CreateTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, error)

	// WithCustomerRulesLock opens a tenant transaction, takes the
	// customer-rules lock (postgres.LockCustomerRulesTx), reads the
	// customer's status on it and calls fn. It commits when fn returns nil.
	// NotFound (customer) when row-level security shows no such customer.
	WithCustomerRulesLock(ctx context.Context, tenantID, customerID string, fn func(tx *sql.Tx, status domain.CustomerStatus) error) error

	// ActiveByCustomer returns the customer's active subscription; found is
	// false when they have none. ActiveByCustomerTx reads it on the
	// caller's transaction.
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
	ActiveByCustomerTx(ctx context.Context, tx *sql.Tx, customerID string) (sub domain.Subscription, found bool, err error)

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
	CancelAtomicWithBill(ctx context.Context, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error)
	// CancelTx is CancelAtomicWithBill on the caller's transaction, which it
	// does not commit.
	CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error)

	// ListPlanIntervals reads the subscription's full billing-interval
	// history in a transaction of its own; ListPlanIntervalsTx reads it on
	// the caller's. A cancel reads it before it plans and again on its
	// transaction, and requires the same rows (ADR-139).
	ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error)
	ListPlanIntervalsTx(ctx context.Context, tx *sql.Tx, subscriptionID string) ([]domain.PlanInterval, error)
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
