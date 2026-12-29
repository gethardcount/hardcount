package subscription

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// SubPlanCurrency is the code of a customer's active subscription and its
// plan's currency (CustomerPlanCurrency). The customer currency pin (ADR-100)
// uses it to keep a customer's billing in one currency.
type SubPlanCurrency struct {
	SubCode  string
	Currency string
}

// PeriodSnapshot is the period state a writer derived its inputs from — the
// status, period start and period end it read before building an invoice or
// computing a new period. A period close and a plan's end each prove it in
// the WHERE of an UPDATE that runs before they write anything (ADR-115), so
// two writers working from the same period can never both commit.
type PeriodSnapshot struct {
	Start  *time.Time // current_billing_period_start
	End    *time.Time // current_billing_period_end
	Status domain.SubscriptionStatus
}

// SnapshotOf captures the period snapshot of the row a caller read.
func SnapshotOf(sub domain.Subscription) PeriodSnapshot {
	return PeriodSnapshot{Start: sub.CurrentBillingPeriodStart, End: sub.CurrentBillingPeriodEnd, Status: sub.Status}
}

// ErrPeriodMoved says that what the caller read changed before it wrote: the
// subscription's period, its plan, or that plan's prices. So what the caller
// built from it is stale. The caller wrote nothing: it rolls
// back and reads again. It is returned when:
//   - the row's period or status no longer matches the caller's
//     PeriodSnapshot: another writer (a period close, a cancel) committed
//     first;
//   - a plan's end finds that the subscription started after the end's
//     instant, or that its period starts after it, or that another plan
//     change committed first (pricePlanEnd, checkPlanNotMovedTx);
//   - a period close or a cancel's final invoice finds a from_now price
//     version on its plan that it did not price (billing proveFromNowTx).
//
// The guard is the PeriodSnapshot match, not a check that the period only
// moves forward (ADR-115).
var ErrPeriodMoved = errors.New("subscription: billing period moved under the caller's snapshot")

// BillingFailureWrite is one failed billing attempt for
// PostgresStore.RecordBillingFailure to save (ADR-119).
type BillingFailureWrite struct {
	// DueSeen is domain.DueInstant of the row the failing attempt worked from.
	// The write lands only while the row's due instant still equals it.
	DueSeen   time.Time
	FailedAt  time.Time
	LastError string
}

type Store interface {
	// CreateOnPlanTx puts sub.CustomerID on sub.PlanID on tx, or on the
	// default plan of tx's mode when sub.PlanID is empty: for a customer
	// create, and for a move. A move's caller holds the customer-rules
	// lock. A customer create needs none: no other transaction can see the
	// customer it inserted. The record takes the plan's name, and its id as
	// its code. found is false, and nothing is written, when no plan is
	// named and the mode has no default. A named plan this account does not
	// have in this mode is refused as invalid (plan_id), and an archived one
	// as invalid state. A record that would start before a record of the
	// customer ended is refused as 409 concurrent_change, with nothing
	// written (refuseStartBeforeEndTx).
	CreateOnPlanTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (created domain.Subscription, found bool, err error)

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
	// locks the row and sets the period boundaries, only while the row still
	// holds `expected` (status, period start, period end). It is the one
	// statement that moves a subscription's period (ADR-115). The period
	// close runs it as the first statement of its tx, so nothing built
	// from a stale snapshot can commit.
	// No row matched: ErrPeriodMoved, or ErrNotFound if the row is gone.
	ClosePeriodTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, periodStart, periodEnd time.Time) error

	// CancelTx cancels the subscription at `at` on tx, which it does not
	// commit, and returns the row as the cancel left it. A plan's end and a
	// move run it under the customer-rules lock, before their other writes.
	//
	// The caller must then write, on the same tx and in this order, the final
	// invoice priced before this call, the audit row and EnqueueCanceledTx,
	// and roll back when one fails. A cancel committed without its invoice
	// would leave a partial period that nothing bills later.
	//
	// Its first statement is an UPDATE that matches only an active row that
	// still holds `expected`'s period start and end, the row the caller
	// priced the bill from (ADR-115, ADR-139). When it
	// matches no row:
	//   - the row is gone: ErrNotFound;
	//   - the row is canceled: InvalidState "already terminated";
	//   - the period or status moved: ErrPeriodMoved. Nothing was written,
	//     and the caller prices again.
	//
	// It then ends the subscription's open billing_intervals row (the one
	// with no ends_at, ADR-101) at `at`, no later than the period end.
	CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time) (domain.Subscription, error)

	// EnqueueCanceledTx queues subscription.canceled on tx, with the row
	// CancelTx returned. It is the last write of a plan's end.
	EnqueueCanceledTx(ctx context.Context, tx *sql.Tx, canceled domain.Subscription) error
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
	// record (ADR-119). Empty = no filter.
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
