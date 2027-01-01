package subscription

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// SubPlanCurrency is the name and the currency of a customer's plan
// (CustomerPlanCurrency).
type SubPlanCurrency struct {
	PlanName string
	Currency string
}

// PeriodSnapshot is a subscription's period and status as a caller read them,
// before it priced a bill from them. ClosePeriodTx and CancelTx write only
// while the row still matches it. So of two callers that priced the same
// period, only one can save (ADR-115).
type PeriodSnapshot struct {
	Start  *time.Time // current_billing_period_start
	End    *time.Time // current_billing_period_end
	Status domain.SubscriptionStatus
}

// SnapshotOf returns the PeriodSnapshot of a row.
func SnapshotOf(sub domain.Subscription) PeriodSnapshot {
	return PeriodSnapshot{Start: sub.CurrentBillingPeriodStart, End: sub.CurrentBillingPeriodEnd, Status: sub.Status}
}

// ErrPeriodMoved means that what the caller priced a bill from changed before
// it could save it. Nothing was written: roll back, read again and price
// again. It is returned when:
//
//   - the period or the status is no longer that of the caller's
//     PeriodSnapshot, because a period close or a cancel committed first;
//   - a plan's end finds that another plan change committed first, or that the
//     subscription or its period started after the end (pricePlanEnd,
//     checkPlanNotMovedTx);
//   - the plan has a from_now price change that the bill did not include
//     (proveFromNowTx, in billing).
var ErrPeriodMoved = errors.New("subscription: billing period moved under the caller's snapshot")

// BillingFailureWrite is a failed billing attempt to save
// (RecordBillingFailure).
type BillingFailureWrite struct {
	// DueSeen is when the period that failed was due (domain.DueInstant). The
	// failure is saved only while the row is still due then.
	DueSeen   time.Time
	FailedAt  time.Time
	LastError string
}

type Store interface {
	// CreateOnPlanTx creates sub on the plan sub.PlanID, or on the default
	// plan when that is empty. It takes the plan's name. found is false, with
	// nothing written, when no plan is named and there is no default.
	//
	// A move must hold the customer-rules lock. A new customer needs no lock,
	// because no other transaction can see them yet.
	//
	// It refuses:
	//   - an unknown plan, as invalid plan_id;
	//   - an archived plan, as invalid state;
	//   - a start before the customer's last plan ended, as 409
	//     concurrent_change (refuseStartBeforeEndTx).
	CreateOnPlanTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (created domain.Subscription, found bool, err error)

	// WithCustomerRulesLock runs fn in a transaction that holds the
	// customer-rules lock (postgres.LockCustomerRulesTx), with the customer's
	// status read under it. It commits when fn returns nil. An unknown
	// customer is a NotFound error.
	WithCustomerRulesLock(ctx context.Context, tenantID, customerID string, fn func(tx *sql.Tx, status domain.CustomerStatus) error) error

	// ActiveByCustomer returns the customer's active subscription, or false
	// when there is none. ActiveByCustomerTx does so on the caller's
	// transaction.
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
	ActiveByCustomerTx(ctx context.Context, tx *sql.Tx, customerID string) (sub domain.Subscription, found bool, err error)

	Get(ctx context.Context, tenantID, id string) (domain.Subscription, error)
	List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error)

	// ClosePeriodTx moves the subscription to its next period, and is the only
	// statement that does (ADR-115). It writes only while the row still
	// matches expected, and returns ErrPeriodMoved when it does not, or
	// ErrNotFound when the row is gone.
	//
	// Call it first in the transaction, so nothing else is written for a
	// period that has moved.
	ClosePeriodTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, periodStart, periodEnd time.Time) error

	// CancelTx cancels the subscription at `at` and returns the row as
	// canceled. It also ends its open billing interval. Call it under the
	// customer-rules lock, before any other write.
	//
	// On the same tx the caller must then write the final invoice, the audit
	// row and EnqueueCanceledTx, and roll back if one fails. A cancel saved
	// without its invoice would leave usage that nothing bills.
	//
	// It writes only while the row is active and still has expected's period,
	// the one the bill was priced from (ADR-139). Otherwise it returns:
	//   - ErrNotFound: the row is gone;
	//   - InvalidState: it is already canceled;
	//   - ErrPeriodMoved: its period moved. Price again.
	CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time) (domain.Subscription, error)

	// EnqueueCanceledTx queues the subscription.canceled event on tx, with the
	// row CancelTx returned.
	EnqueueCanceledTx(ctx context.Context, tx *sql.Tx, canceled domain.Subscription) error
}

// ListBillingFailing is the one value of ListFilter.Billing and of ?billing=
// on GET /v1/subscriptions.
const ListBillingFailing = "failing"

type ListFilter struct {
	TenantID   string
	CustomerID string
	PlanID     string // The subscription's plan
	Status     string
	// Billing is ListBillingFailing to list only the subscriptions whose last
	// billing attempt failed (ADR-119), or empty for all.
	Billing string
	// Search keeps the subscriptions whose name or ID contains this text, in
	// any case. Empty keeps all.
	Search string
	Limit  int
	Offset int
	// Sort is a key of subscriptionSort. Empty is created_at.
	Sort string
	// SortDir is "asc" or "desc". Empty is desc.
	SortDir string
}
