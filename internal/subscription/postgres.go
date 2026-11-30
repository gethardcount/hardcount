package subscription

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/listorder"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db     *postgres.DB
	outbox OutboxEnqueuer
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// OutboxEnqueuer queues an outbound webhook event on the caller's tx, so the
// event commits or rolls back with the state change (ADR-040 transactional
// outbox). *webhook.OutboxStore satisfies it. It is declared here so this
// package does not import webhook; the invoice and credit stores declare the
// same interface for their events.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer wires the subscription's webhook events. Every
// subscription.* event is queued in the transaction of the change it reports
// (ADR-040), so the change and its event commit together: a crash, a
// cancelled request or a lost lease after the commit cannot drop the event.
// The router wires it, and webhook.MustWiredOutbox refuses to boot without
// it. Unset (narrow tests), no events are queued.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// enqueueLifecycle queues one subscription event on the caller's tx,
// carrying sub (ADR-131), which the caller passes as the transaction wrote
// it. An enqueue error fails the change, so a change never commits without
// its event. No-op when the outbox is not wired.
func (s *PostgresStore) enqueueLifecycle(ctx context.Context, tx *sql.Tx, eventType string, sub domain.Subscription, extra map[string]any) error {
	if s.outbox == nil {
		return nil
	}
	if _, err := s.outbox.Enqueue(ctx, tx, sub.TenantID, eventType, domain.SubscriptionWebhookData(sub, extra)); err != nil {
		return fmt.Errorf("enqueue %s: %w", eventType, err)
	}
	return nil
}

// EnqueueEventTx queues eventType for subscription subID on the caller's
// tx, carrying the subscription as tx reads it and extra beside it. A plan
// change calls it after its last write to the subscription, so the event
// shows what GET returns after the commit. An error fails the change. The
// tenantID argument is unused: the tx carries the tenant's RLS scope.
func (s *PostgresStore) EnqueueEventTx(ctx context.Context, tx *sql.Tx, _ string, subID, eventType string, extra map[string]any) error {
	if s.outbox == nil {
		return nil
	}
	sub, err := readSubTx(ctx, tx, subID)
	if err != nil {
		return fmt.Errorf("read the subscription for %s: %w", eventType, err)
	}
	return s.enqueueLifecycle(ctx, tx, eventType, sub, extra)
}

// readSubTx reads subscription id on tx.
func readSubTx(ctx context.Context, tx *sql.Tx, id string) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM subscriptions WHERE id = $1`, id), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Subscription{}, errs.ErrNotFound
	}
	return sub, err
}

// finishCancelTx is the last write of every cancel writer: it clears the
// row's cancel schedule and pending plan change (retireLiveOnlyStateTx), then
// queues subscription.canceled with the row as the transaction leaves it, so
// the event shows what the API shows after the commit.
func (s *PostgresStore) finishCancelTx(ctx context.Context, tx *sql.Tx, id string, extra map[string]any) (domain.Subscription, error) {
	sub, err := retireLiveOnlyStateTx(ctx, tx, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCanceled, sub, extra); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ---------------------------------------------------------------------------
// Column sets
// ---------------------------------------------------------------------------

const subCols = `id, tenant_id, code, display_name, customer_id,
	COALESCE(plan_id,''), COALESCE(pending_plan_id,''), pending_plan_effective_at,
	status, billing_time,
	started_at, canceled_at,
	COALESCE(cancel_at_period_end, false),
	current_billing_period_start, current_billing_period_end, next_billing_at,
	COALESCE(billing_anchor_day, 0),
	billing_failed_for, billing_failure_count, billing_failed_at,
	billing_next_attempt_at, COALESCE(billing_last_error,''),
	created_at, updated_at`

// ---------------------------------------------------------------------------
// Subscription CRUD
// ---------------------------------------------------------------------------

// Create writes a subscription in one transaction: CreateWithBill with no
// billFn. sub.PlanID is required.
func (s *PostgresStore) Create(ctx context.Context, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	return s.CreateWithBill(ctx, tenantID, sub, nil)
}

// CreateWithBill inserts the subscription and runs billFn in the same
// transaction. billFn inserts the day-1 in_advance invoice; nil means a plain
// create. A billing failure rolls the whole create back, so no active
// subscription is left without its first invoice. No later run bills that
// first period: the cycle scheduler bills the upcoming period and skips the
// in_advance period that just elapsed, so a lost day-1 invoice is revenue
// lost for good.
//
// The external steps (tax commit, auto-charge) run after the commit, in the
// caller's FinalizeOnCreateInvoice (ADR-056).
func (s *PostgresStore) CreateWithBill(ctx context.Context, tenantID string, sub domain.Subscription, billFn func(tx *sql.Tx, created domain.Subscription) error) (domain.Subscription, error) {
	if sub.PlanID == "" {
		return domain.Subscription{}, errs.Required("plan_id")
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	created, err := s.createInTx(ctx, tx, tenantID, sub)
	if err != nil {
		return domain.Subscription{}, err
	}

	if billFn != nil {
		if err := billFn(tx, created); err != nil {
			return domain.Subscription{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return created, nil
}

// createInTx inserts the subscription row and its billing interval, and
// queues subscription.created, on tx without committing, so the day-1
// invoice of CreateWithBill joins the same transaction.
func (s *PostgresStore) createInTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	id := postgres.NewID("hc_sub")
	now := clock.Now(ctx)

	// The customer-rules lock comes before the insert, so the
	// customer's status and every check after it (the meter check below,
	// the currency check in billFn) read what earlier creates, plan changes
	// and customer updates committed.
	status, err := lockCustomerRulesTx(ctx, tx, tenantID, sub.CustomerID)
	if errors.Is(err, errs.ErrNotFound) {
		return domain.Subscription{}, errs.NotFound("customer")
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if status == domain.CustomerStatusArchived {
		return domain.Subscription{}, errs.InvalidState("customer is archived — unarchive the customer before creating a subscription")
	}

	// Before the insert, so a customer already on the plan gets
	// already_on_plan and not a taken code.
	if err := refuseSecondOnPlanTx(ctx, tx, sub.CustomerID, "", sub.PlanID); err != nil {
		return domain.Subscription{}, err
	}

	// The plan's foreign-key check takes the plan FOR KEY SHARE, so a price
	// write on it (which holds it FOR UPDATE) commits before or after this
	// create, never during (ADR-130 §4).
	err = scanSubRow(tx.QueryRowContext(ctx, `
		INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status,
			billing_time, started_at,
			current_billing_period_start, current_billing_period_end, next_billing_at,
			billing_anchor_day,
			created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$14)
		RETURNING `+subCols,
		id, tenantID, sub.Code, sub.DisplayName, sub.CustomerID, sub.PlanID,
		sub.Status, sub.BillingTime, postgres.NullableTime(sub.StartedAt),
		postgres.NullableTime(sub.CurrentBillingPeriodStart),
		postgres.NullableTime(sub.CurrentBillingPeriodEnd),
		postgres.NullableTime(sub.NextBillingAt),
		sub.BillingAnchorDay,
		now,
	), &sub)

	if err != nil {
		if postgres.UniqueViolationConstraint(err) != "" {
			return domain.Subscription{}, errs.AlreadyExists("code",
				fmt.Sprintf("subscription code %q already exists", sub.Code))
		}
		return domain.Subscription{}, err
	}
	if err := refuseMeterOverlapTx(ctx, tx, sub.ID, sub.PlanID); err != nil {
		return domain.Subscription{}, err
	}

	// Open the subscription's first billing interval at its period start, on
	// the same tx (ADR-101). The period start is already snapped to the day.
	if err := intervalOpen(ctx, tx, sub, "create"); err != nil {
		return domain.Subscription{}, err
	}

	// Queue subscription.created on the create's tx, so the event is saved
	// only if the create commits.
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCreated, sub, nil); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM subscriptions WHERE id = $1`, id), &sub)
	if err == sql.ErrNoRows {
		return domain.Subscription{}, errs.ErrNotFound
	}
	return sub, err
}

func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// A limit of 0 or less gets 50 rows; a limit over 100 gets 100.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildSubWhere(filter)

	var total int
	countQuery := `SELECT COUNT(*) FROM subscriptions s` + where
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderBy, err := subscriptionOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, 0, err
	}
	query := `SELECT ` + qualifiedSubCols("s") + ` FROM subscriptions s` + where +
		` ORDER BY ` + orderBy +
		` LIMIT $` + fmt.Sprintf("%d", len(args)+1) + ` OFFSET $` + fmt.Sprintf("%d", len(args)+2)
	args = append(args, limit, filter.Offset)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var subs []domain.Subscription
	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return nil, 0, err
		}
		subs = append(subs, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return subs, total, nil
}

// ListLiveByCustomer returns every active subscription of the customer,
// oldest first, in one read with no count and no page. A customer with more
// than 1000 is an error, so no caller works on a part of them.
func (s *PostgresStore) ListLiveByCustomer(ctx context.Context, tenantID, customerID string) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	return s.ListLiveByCustomerTx(ctx, tx, customerID)
}

// ListLiveByCustomerTx is ListLiveByCustomer on the caller's transaction.
func (s *PostgresStore) ListLiveByCustomerTx(ctx context.Context, tx *sql.Tx, customerID string) ([]domain.Subscription, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.customer_id = $1 AND s.status = 'active'
		ORDER BY s.created_at ASC, s.id ASC LIMIT 1001
	`, customerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var subs []domain.Subscription
	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(subs) > 1000 {
		return nil, fmt.Errorf("customer %s has more than 1000 active subscriptions", customerID)
	}
	return subs, nil
}

// CancelAtomicWithBill cancels the subscription at `at` and runs billFn in
// the same transaction. billFn inserts the final invoice the caller planned;
// it may be nil. A billing failure rolls the cancel back. Otherwise a
// canceled subscription would keep a partial period that is never invoiced:
// nothing else bills it later. The external finalize (tax commit,
// auto-charge) runs after the commit, in the caller's
// FinalizeOnCreateInvoice (ADR-056).
//
// billFn gets the row as the cancel UPDATE left it. The row returned, and
// the one subscription.canceled carries, is the row after finishCancelTx
// cleared its cancel schedule and pending plan change.
//
// The first statement is an UPDATE that matches only an active row that
// still holds `expected`: the status, period start and next_billing_at the
// caller priced the bill from (ADR-115, ADR-139). When it matches no row:
//   - the row is gone: ErrNotFound;
//   - the row is canceled: InvalidState "already terminated", the answer to
//     a second cancel;
//   - anything else moved: ErrPeriodMoved. Nothing was written, and the
//     caller plans again from the new row.
func (s *PostgresStore) CancelAtomicWithBill(ctx context.Context, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	var canceled domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET status = 'canceled', canceled_at = $1, updated_at = $1
		WHERE id = $2
		  AND status = 'active'
		  AND status = $3
		  AND current_billing_period_start IS NOT DISTINCT FROM $4
		  AND next_billing_at              IS NOT DISTINCT FROM $5
		RETURNING `+subCols,
		at, id, string(expected.Status), expected.Start, expected.Next,
	), &canceled)
	if err == sql.ErrNoRows {
		var current string
		err2 := tx.QueryRowContext(ctx, `SELECT status FROM subscriptions WHERE id = $1`, id).Scan(&current)
		if err2 == sql.ErrNoRows {
			return domain.Subscription{}, errs.ErrNotFound
		}
		if err2 != nil {
			return domain.Subscription{}, err2
		}
		if current == string(domain.SubscriptionCanceled) {
			return domain.Subscription{}, errAlreadyTerminated(domain.SubscriptionStatus(current))
		}
		return domain.Subscription{}, ErrPeriodMoved
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	// ADR-101: an immediate cancel closes the open interval at the cancel
	// instant, no later than the end of the period the final invoice covers.
	if err := intervalCloseForCancel(ctx, tx, canceled, at); err != nil {
		return domain.Subscription{}, err
	}
	if billFn != nil {
		if err := billFn(tx, canceled); err != nil {
			return domain.Subscription{}, err
		}
	}
	// canceled_by comes from cancelActorLabel — the SAME rule the ADR-090
	// audit row in this transaction uses, so the webhook and the audit
	// evidence can never disagree about who canceled.
	if canceled, err = s.finishCancelTx(ctx, tx, id, map[string]any{"canceled_by": cancelActorLabel(ctx)}); err != nil {
		return domain.Subscription{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return canceled, nil
}

// retireLiveOnlyStateTx clears, on a subscription its caller canceled in tx,
// the state that only says what a live subscription does next: the cancel
// schedule and the pending plan change. Each cancel writer runs it as the
// last write of its transaction and returns its row. Left on the row, they
// would show a scheduled cancel (with Undo) or a coming plan change on a
// canceled subscription, in the API and the dashboard. Clear here any column
// added later that only a live subscription uses.
func retireLiveOnlyStateTx(ctx context.Context, tx *sql.Tx, id string) (domain.Subscription, error) {
	var sub domain.Subscription
	if err := scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET cancel_at_period_end = false,
		    pending_plan_id = NULL,
		    pending_plan_effective_at = NULL
		WHERE id = $1 AND status = 'canceled'
		RETURNING `+subCols,
		id,
	), &sub); err != nil {
		return domain.Subscription{}, fmt.Errorf("clear the canceled subscription's cancel schedule and plan change: %w", err)
	}
	return sub, nil
}

// ScheduleCancellation sets the cancel at the end of the current period,
// which the period's close carries out (FireScheduledCancellationTx). It
// queues subscription.cancel_scheduled in the same transaction and returns
// the updated subscription, the shape the handler answers elsewhere.
//
// The UPDATE matches an active row only. Zero rows on a row that exists mean
// it was canceled after the caller read it as active: InvalidState (409,
// re-read).
func (s *PostgresStore) ScheduleCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	now := clock.Now(ctx)
	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET cancel_at_period_end = true, updated_at = $1
		WHERE id = $2 AND status = 'active'
		RETURNING `+subCols,
		now, id,
	), &sub)
	if err == sql.ErrNoRows {
		var currentStatus string
		err2 := tx.QueryRowContext(ctx, `SELECT status FROM subscriptions WHERE id = $1`, id).Scan(&currentStatus)
		if err2 == sql.ErrNoRows {
			return domain.Subscription{}, errs.ErrNotFound
		}
		if err2 != nil {
			return domain.Subscription{}, err2
		}
		return domain.Subscription{}, errs.InvalidState(fmt.Sprintf(
			"This subscription just changed from %s to %s. Refresh the page and try again.",
			domain.SubscriptionActive, currentStatus))
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	// Queue subscription.cancel_scheduled with the updated row. It carries
	// cancel_at_period_end and cancel_effective_at (when the cancel lands),
	// which scanSubRow derives.
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCancelScheduled, sub, nil); err != nil {
		return domain.Subscription{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ClearScheduledCancellation clears a scheduled cancel and queues
// subscription.cancel_cleared in the same transaction. A row with no
// schedule is not written and returns ErrNoScheduledCancel. So only a clear
// that changed the row sends the event: of two concurrent clears, the second
// sees the cleared row. errs.ErrNotFound when the subscription doesn't exist.
//
// Status is not checked: every cancel writer clears the schedule in its own
// transaction (retireLiveOnlyStateTx), and migration 192 cleared the rows
// earlier cancels left, so on a canceled subscription this changes nothing.
func (s *PostgresStore) ClearScheduledCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	now := clock.Now(ctx)
	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET cancel_at_period_end = false, updated_at = $1
		WHERE id = $2
		  AND cancel_at_period_end
		RETURNING `+subCols,
		now, id,
	), &sub)
	if err == sql.ErrNoRows {
		var exists bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscriptions WHERE id = $1)`, id).Scan(&exists); e != nil {
			return domain.Subscription{}, e
		}
		if !exists {
			return domain.Subscription{}, errs.ErrNotFound
		}
		return domain.Subscription{}, ErrNoScheduledCancel
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCancelCleared, sub, nil); err != nil {
		return domain.Subscription{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// FireScheduledCancellationTx cancels a subscription flagged
// cancel_at_period_end, on the caller's transaction. The period close
// (billing.Engine) runs it as the first statement of its transaction, so the
// final invoice it inserts afterwards commits or rolls back with the cancel
// (ADR-115). It differs from CancelAtomicWithBill in two ways: canceled_at is
// `at`, the period boundary the close bills to, not the time its run started;
// and it runs on the caller's transaction. Both end in finishCancelTx, which
// clears cancel_at_period_end and the pending plan change.
//
// The UPDATE matches only an active row whose period start and
// next_billing_at still equal `expected`. So a period close planned from a
// period another writer has since moved (another period close, a cancel)
// writes nothing. When it matches no row:
//   - the row is gone: ErrNotFound;
//   - otherwise ErrPeriodMoved, for "already canceled" and "period moved"
//     alike. In both cases the period close's snapshot is stale, so it rolls
//     back and reads again. Its one retry then finds the subscription
//     canceled, or plans against the new period.
func (s *PostgresStore) FireScheduledCancellationTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected PeriodSnapshot, at time.Time) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET status = 'canceled',
		    canceled_at = $1,
		    cancel_at_period_end = false,
		    updated_at = $1
		WHERE id = $2 AND status = 'active'
		  AND current_billing_period_start IS NOT DISTINCT FROM $3
		  AND next_billing_at              IS NOT DISTINCT FROM $4
		RETURNING `+subCols,
		at, id, expected.Start, expected.Next,
	), &sub)
	if err == sql.ErrNoRows {
		var exists bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscriptions WHERE id = $1)`, id).Scan(&exists); e != nil {
			return domain.Subscription{}, e
		}
		if !exists {
			return domain.Subscription{}, errs.ErrNotFound
		}
		return domain.Subscription{}, ErrPeriodMoved
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	// Close the open billing interval at `at`, the period close's instant,
	// and no later than the end of the period the cancel fires against
	// (ADR-101).
	if err := intervalCloseForCancel(ctx, tx, sub, at); err != nil {
		return domain.Subscription{}, err
	}

	// Clear the cancel schedule and pending plan change, and queue
	// subscription.canceled with canceled_by "schedule". This may run before
	// the final invoice insert: the period close built that invoice from its
	// snapshot before this transaction began.
	return s.finishCancelTx(ctx, tx, id, map[string]any{"canceled_by": "schedule"})
}

// WithTenantTx runs fn inside one tenant-scoped transaction: commit when fn
// returns nil, rollback otherwise. The period close (billing.Engine) opens
// its transaction here. It runs ClosePeriodTx or FireScheduledCancellationTx
// as the first statement, then passes the same *sql.Tx to the invoice and
// settings stores. This store opens it because it owns the subscription's
// period columns, as CancelAtomicWithBill opens its own.
func (s *PostgresStore) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	return s.db.WithTenantTx(ctx, tenantID, fn)
}

// GetDueBilling returns up to limit active subscriptions, across every
// tenant in ctx's livemode, that are due by dueBy and not in exclude, oldest
// next_billing_at first. Only the replica holding the billing lease
// (leader.RoleBilling) may call it. It takes two instants:
//   - now is the clock time the run read once at its start. The
//     billing-failure check (ADR-119) compares a failing subscription's next
//     attempt against it, so its wait is not stretched by the invoice grace.
//   - dueBy is now less INVOICE_GRACE_PERIOD (ADR-120). A row is due once its
//     due instant (domain.SubscriptionDueInstantSQL, the period end) is at or
//     before dueBy. billSubscription checks the same instant: if this scan
//     admitted a row that billSubscription then declined, the run would save
//     errStillDue as a failure on a healthy subscription.
func (s *PostgresStore) GetDueBilling(ctx context.Context, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	// Take the billing leader's token (ADR-114). The query below proves it
	// with leader_fence in its own snapshot, so a caller whose lease expired
	// or passed to another holder reads no rows. Outside a leader's tick Fence
	// returns an error; there is no unfenced fallback.
	token, err := leader.Fence(ctx, leader.RoleBilling)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 50
	}

	// Select the due subscriptions of every tenant, under TxBypass:
	//   - livemode: TxBypass does not set app.livemode, so the WHERE filters
	//     on ctx's livemode. The scheduler runs once per livemode. Without the
	//     filter, a test-mode subscription would reach the per-subscription
	//     TxTenant reads (plan, settings), which default to live and fail
	//     without a word.
	//   - exclude: subscriptions the billing run (drainDue) already tried this
	//     run. pgx sends a nil slice as NULL, and NOT (id = ANY(NULL)) is
	//     NULL, which would drop every row; the COALESCE prevents that. The
	//     run's first page always passes nil.
	//   - billing-failure check (ADR-119): skip a subscription whose saved
	//     failure is parked (no next attempt; it waits for an operator's
	//     retry), or whose next attempt is after now. It runs
	//     before the LIMIT, so failing subscriptions do not fill every
	//     oldest-first page. GetDueBillingForTenant uses the same clause.
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.status = 'active'
		  AND s.livemode = $1
		  AND `+domain.SubscriptionDueInstantSQL("s")+` <= $7
		  AND `+domain.SubscriptionBillingGateSQL("s", "$2")+`
		  AND leader_fence($4, $5)
		  AND NOT (s.id = ANY(COALESCE($6::text[], '{}')))
		ORDER BY s.next_billing_at ASC LIMIT $3
		FOR UPDATE OF s SKIP LOCKED
	`, live, now, limit, string(leader.RoleBilling), token, exclude, dueBy)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []domain.Subscription
	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// GetDueBillingForTenant is GetDueBilling for one tenant, for the
// operator-triggered run (POST /v1/billing/run). GetDueBilling crosses every
// tenant with TxBypass for the scheduled run. This runs TxTenant, so the
// subscriptions RLS policy (migration 0020) limits the result to the
// tenant's own subscriptions in its livemode. A manual run can never read or
// bill another tenant's subscriptions.
//
// FOR UPDATE SKIP LOCKED keeps a manual run and the scheduled run from
// waiting on the same row during this read. It does not prevent double
// billing: these locks are released when this read's transaction rolls back,
// before billSubscription runs. ClosePeriodTx prevents it: it is the first
// statement of the period close's transaction, so the run that loses gets
// ErrPeriodMoved before any invoice insert, writes nothing and reads again.
// idx_invoices_billing_period_dedup is only a backstop; a 23505 from it
// fails the attempt and is saved as a billing failure.
//
// now and dueBy: see GetDueBilling. A manual run also waits
// INVOICE_GRACE_PERIOD after a period ends; otherwise one call would close
// every period still inside that grace.
func (s *PostgresStore) GetDueBillingForTenant(ctx context.Context, tenantID string, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 50
	}

	// Select this tenant's due subscriptions, as GetDueBilling does. No
	// tenant_id or livemode filter: TxTenant sets app.tenant_id and
	// app.livemode, and the RLS policy scopes the query to both. exclude, its
	// COALESCE and the billing-failure check work as in GetDueBilling (ADR-119).
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.status = 'active'
		  AND `+domain.SubscriptionDueInstantSQL("s")+` <= $4
		  AND `+domain.SubscriptionBillingGateSQL("s", "$1")+`
		  AND NOT (s.id = ANY(COALESCE($3::text[], '{}')))
		ORDER BY s.next_billing_at ASC LIMIT $2
		FOR UPDATE OF s SKIP LOCKED
	`, now, limit, exclude, dueBy)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []domain.Subscription
	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// ClosePeriodTx moves the subscription to its next period. It sets the
// period start, period end and next_billing_at only while status, period
// start and next_billing_at still equal expected, the PeriodSnapshot the
// caller read. It is the one statement that moves a subscription's period
// (ADR-115). No row matched: ErrPeriodMoved, or ErrNotFound when the row is
// gone.
//
// The UPDATE locks the row FOR NO KEY UPDATE, as an UPDATE does when no
// column it sets is in a unique index (the key from migration 0020 is
// (tenant_id, livemode, code)). Under READ COMMITTED, a second period close
// that waits on this lock re-checks the WHERE against the row the first one
// committed. It matches no row and writes nothing, and the engine rolls back
// its transaction before any invoice exists.
//
// billing_anchor_day is left as it is. tenantID is unused; it keeps the
// signature of the store's other *Tx methods, and the tx carries the RLS
// scope.
func (s *PostgresStore) ClosePeriodTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected PeriodSnapshot, periodStart, periodEnd, nextBillingAt time.Time) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		   SET current_billing_period_start = $1,
		       current_billing_period_end   = $2,
		       next_billing_at              = $3,
		       updated_at                   = $4
		 WHERE id = $5
		   AND status = $6
		   AND current_billing_period_start IS NOT DISTINCT FROM $7
		   AND next_billing_at              IS NOT DISTINCT FROM $8
	`, periodStart, periodEnd, nextBillingAt, clock.Now(ctx), id,
		string(expected.Status), expected.Start, expected.Next)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscriptions WHERE id = $1)`, id).Scan(&exists); e != nil {
			return e
		}
		if !exists {
			return errs.ErrNotFound
		}
		return ErrPeriodMoved
	}
	return nil
}

// RecordBillingFailure saves one counted billing failure on a subscription
// (ADR-119) and reports whether a row was written. It writes only the five
// billing_* columns: never status, the period or next_billing_at,
// and not updated_at, so it cannot make any period closer's CAS pass or miss.
//
// The WHERE carries the guards; zero rows is a normal outcome, not an error:
//
//   - Due instant equals the one the failing attempt read. A failure that
//     lands after another writer finished that work (a superseded leader, a
//     manual run that lost the race) matches nothing.
//   - The count the row holds for this due instant equals the count the
//     attempt read. Two runs that fail the same attempt count once.
//   - Status is active.
//
// Columns left by an older due instant count as zero, so the count restarts
// at 1 for new work.
func (s *PostgresStore) RecordBillingFailure(ctx context.Context, tenantID, id string, f BillingFailureWrite) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)

	due := domain.SubscriptionDueInstantSQL("s")
	res, err := tx.ExecContext(ctx, `
		UPDATE subscriptions s
		   SET billing_failed_for      = `+due+`,
		       billing_failure_count   = $3,
		       billing_failed_at       = $4,
		       billing_next_attempt_at = $5,
		       billing_last_error      = $6
		 WHERE s.id = $1
		   AND s.status = 'active'
		   AND `+due+` IS NOT NULL
		   AND `+due+` IS NOT DISTINCT FROM $2::timestamptz
		   AND (CASE WHEN s.billing_failed_for IS NOT DISTINCT FROM `+due+`
		             THEN s.billing_failure_count ELSE 0 END) = $7
	`, id, f.DueSeen, f.Attempts, f.FailedAt, postgres.NullableTime(f.NextAttemptAt), f.LastError, f.ObservedAttempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	return true, tx.Commit()
}

// ClearBillingFailure is the operator retry's write (ADR-119): it removes the
// live failure record of a subscription and runs inTx on the same transaction
// before commit, so the audit row and the clear share fate. It returns the
// record that was cleared.
//
// A subscription with no live record (never failed, already billed, already
// cleared by a concurrent retry) gets InvalidState with code
// billing_not_failing and inTx is not called. errs.ErrNotFound when the row
// does not exist. Like RecordBillingFailure it writes only the five billing_*
// columns.
func (s *PostgresStore) ClearBillingFailure(ctx context.Context, tenantID, id string, inTx func(tx *sql.Tx, cleared domain.BillingFailure) error) (domain.BillingFailure, error) {
	var cleared domain.BillingFailure
	err := s.db.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		var failedAt, nextAttemptAt sql.NullTime
		var count int
		var lastError string
		// The CTE locks the row and reads the record before the UPDATE nulls
		// it; a second retry blocked on the lock re-evaluates the predicate
		// and finds nothing.
		err := tx.QueryRowContext(ctx, `
			WITH prev AS (
				SELECT s.id, s.billing_failure_count, COALESCE(s.billing_last_error,'') AS billing_last_error,
				       s.billing_failed_at, s.billing_next_attempt_at
				  FROM subscriptions s
				 WHERE s.id = $1 AND `+domain.SubscriptionBillingFailingSQL("s")+`
				   FOR NO KEY UPDATE
			)
			UPDATE subscriptions s
			   SET billing_failed_for = NULL, billing_failure_count = 0, billing_failed_at = NULL,
			       billing_next_attempt_at = NULL, billing_last_error = NULL
			  FROM prev
			 WHERE s.id = prev.id
			RETURNING prev.billing_failure_count, prev.billing_last_error, prev.billing_failed_at, prev.billing_next_attempt_at
		`, id).Scan(&count, &lastError, &failedAt, &nextAttemptAt)
		if err == sql.ErrNoRows {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscriptions WHERE id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errs.ErrNotFound
			}
			return errs.InvalidState("billing is not failing on this subscription; there is nothing to retry").WithCode("billing_not_failing")
		}
		if err != nil {
			return err
		}
		cleared = newBillingFailure(count, lastError, failedAt, nextAttemptAt)
		if inTx == nil {
			return nil
		}
		return inTx(tx, cleared)
	})
	if err != nil {
		return domain.BillingFailure{}, err
	}
	return cleared, nil
}

// ---------------------------------------------------------------------------
// Plan writers
// ---------------------------------------------------------------------------

// lockCustomerRulesTx takes the customer-rules lock
// (postgres.LockCustomerRulesTx) on tx, then reads the customer's status.
// The read comes after the lock, so it sees an archive or unarchive that
// committed before the lock. ErrNotFound when RLS shows no such customer.
//
// Every subscription writer that a rule across the customer's subscriptions
// checks (such as the meter-overlap check) takes this lock:
//   - a create, after it reads the clock;
//   - a plan change (LockForPlanChangeTx), right after it locks its
//     subscription row.
//
// Each takes it before it locks its plan and before any invoice, credit note
// or invoice number.
func lockCustomerRulesTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) (domain.CustomerStatus, error) {
	if err := postgres.LockCustomerRulesTx(ctx, tx, tenantID, customerID); err != nil {
		return "", err
	}
	var status domain.CustomerStatus
	err := tx.QueryRowContext(ctx, `SELECT status FROM customers WHERE id = $1`, customerID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errs.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read customer %s: %w", customerID, err)
	}
	return status, nil
}

// refuseSecondOnPlanTx refuses to put a customer on planID when another active
// subscription of the customer, not exceptSubID, has planID as its plan or
// pending plan. Two would bill the plan's base fee twice.
//
// A create and a schedule call it, holding the customer-rules lock
// (lockCustomerRulesTx) until they commit, so each reads what the other
// committed. ApplyDuePlanChange needs no check: it makes a pending plan the
// plan, and the pending plan was counted when it was scheduled.
func refuseSecondOnPlanTx(ctx context.Context, tx *sql.Tx, customerID, exceptSubID, planID string) error {
	var code string
	err := tx.QueryRowContext(ctx, `
		SELECT code FROM subscriptions
		WHERE customer_id = $1 AND status = 'active' AND id <> $2
		  AND (plan_id = $3 OR pending_plan_id = $3)
		ORDER BY code
		LIMIT 1`, customerID, exceptSubID, planID).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check for another subscription on the plan: %w", err)
	}
	return errs.AlreadyExists("plan_id", fmt.Sprintf(
		"subscription %q of this customer already has this plan, now or from its next period; cancel that subscription, or its scheduled plan change, or choose another plan",
		code)).WithCode("already_on_plan")
}

// refuseTimingChangeTx refuses a scheduled change from planID to a plan with
// another billing timing. From in_advance to in_arrears, the close that
// applied it would bill a period that is already invoiced, and fail on every
// run if it had anything to bill.
//
// It runs after the write that names newPlanID: that write's foreign-key check
// holds the plan FOR KEY SHARE, so a timing edit, which locks it FOR UPDATE,
// committed first and is read here, or waits and finds the plan used. A write
// that names the plan already pending takes no lock and needs none: the plan
// was used before it.
func refuseTimingChangeTx(ctx context.Context, tx *sql.Tx, planID, newPlanID string) error {
	var current, next domain.BillTiming
	if err := tx.QueryRowContext(ctx, `
		SELECT own.base_bill_timing, next.base_bill_timing FROM plans own, plans next
		WHERE own.id = $1 AND next.id = $2`, planID, newPlanID).Scan(&current, &next); err != nil {
		return fmt.Errorf("check the plans' billing timing: %w", err)
	}
	if current == next {
		return nil
	}
	which := "This subscription's plan bills its base fee at the start of each period, and the new plan doesn't."
	if next == domain.BillInAdvance {
		which = "The new plan bills its base fee at the start of each period, and this subscription's plan doesn't."
	}
	return errs.Invalid("plan_id", which+" A plan change can't switch that: cancel the subscription and create a new one on the new plan.")
}

// refuseMeterOverlapTx runs the double-billing guard
// (Service.rejectMeterOverlap) again on the write's transaction, after the
// write: planID, which the write just put on subscription subID as its
// plan_id or pending_plan_id (a scheduled change), must price no meter that
// another active subscription of the customer prices on either of those.
//
// Against other subscription writers the check is complete: a create and a
// plan change (LockForPlanChangeTx) both hold lockCustomerRulesTx from
// before this check until commit, so each reads the other's committed
// subscription.
//
// Against price writes: the service checked the plan's meters before the
// transaction, and a price for a new meter can commit in between. A price
// write holds its plan FOR UPDATE, and the write's foreign-key check holds
// the plan FOR KEY SHARE before this check. So a price that committed first
// is read here, and a later one waits, then sees the subscription and
// refuses the meter (pricing's 409 meter_overlap). A price write takes no
// customer lock, so one race is left (ADR-130 Risks): a price for meter M
// added to plan A, which the customer is on, and a create of the customer's
// subscription on plan B, which prices M, can both commit.
func refuseMeterOverlapTx(ctx context.Context, tx *sql.Tx, subID, planID string) error {
	var meterID, code string
	err := tx.QueryRowContext(ctx, `
		SELECT pp.meter_id, s2.code
		FROM subscriptions own
		JOIN plan_prices pp ON pp.plan_id = $2
		JOIN subscriptions s2 ON s2.customer_id = own.customer_id AND s2.status = 'active' AND s2.id <> own.id
		JOIN plan_prices pb ON pb.meter_id = pp.meter_id AND (pb.plan_id = s2.plan_id OR pb.plan_id = s2.pending_plan_id)
		WHERE own.id = $1
		ORDER BY pp.meter_id, s2.code
		LIMIT 1`, subID, planID).Scan(&meterID, &code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check meter overlap: %w", err)
	}
	return errMeterOverlap(code, meterID)
}

// errMeterOverlap is the double-billing guard's refusal: subscription code
// of the same customer already bills meterID.
func errMeterOverlap(code, meterID string) error {
	return errs.InvalidState(fmt.Sprintf(
		"subscription %q already bills meter %s for this customer — usage would be invoiced twice; cancel that subscription first, or pick a plan that does not bill it",
		code, meterID))
}

// LockForPlanChangeTx locks the subscription row FOR NO KEY UPDATE on tx and
// returns it as that select read it, then takes the customer-rules lock
// (lockCustomerRulesTx) for the row's customer, so the plan-change checks
// after it see every committed change to the row and to the customer's other
// subscriptions (Store.LockForPlanChangeTx). tenantID keys the customer-rules
// lock; the tx carries the RLS scope.
func (s *PostgresStore) LockForPlanChangeTx(ctx context.Context, tx *sql.Tx, tenantID string, subscriptionID string) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM subscriptions WHERE id = $1 FOR NO KEY UPDATE`, subscriptionID), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if _, err := lockCustomerRulesTx(ctx, tx, tenantID, sub.CustomerID); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// SetPendingPlanTx schedules pendingPlanID to take effect at effectiveAt, on
// tx, then checks on it the rules a write since the caller's reads can break:
// one subscription per plan, the bill timing and the meter overlap. The caller
// holds the row lock from LockForPlanChangeTx, so the change rests on the
// state the caller checked. The UPDATE takes the lock itself if the caller
// did not.
func (s *PostgresStore) SetPendingPlanTx(ctx context.Context, tx *sql.Tx, _ string, subscriptionID, pendingPlanID string, effectiveAt time.Time) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET pending_plan_id = $1,
		    pending_plan_effective_at = $2,
		    updated_at = $3
		WHERE id = $4
		RETURNING `+subCols,
		pendingPlanID, effectiveAt, clock.Now(ctx), subscriptionID,
	), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := refuseSecondOnPlanTx(ctx, tx, sub.CustomerID, subscriptionID, pendingPlanID); err != nil {
		return domain.Subscription{}, err
	}
	if err := refuseTimingChangeTx(ctx, tx, sub.PlanID, pendingPlanID); err != nil {
		return domain.Subscription{}, err
	}
	if err := refuseMeterOverlapTx(ctx, tx, subscriptionID, pendingPlanID); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ClearPendingPlan cancels the subscription's scheduled plan change and
// queues subscription.pending_change.canceled in the same transaction. The
// UPDATE writes only a row that still has a change scheduled, under the row
// lock ApplyDuePlanChange also takes, so a clear that lost to another clear
// or to the apply returns ErrNoPendingChange and writes and sends nothing.
// ErrNotFound when the row is gone.
func (s *PostgresStore) ClearPendingPlan(ctx context.Context, tenantID, subscriptionID string) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET pending_plan_id = NULL,
		    pending_plan_effective_at = NULL,
		    updated_at = $1
		WHERE id = $2
		  AND pending_plan_id IS NOT NULL
		RETURNING `+subCols,
		clock.Now(ctx), subscriptionID,
	), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscriptions WHERE id = $1)`, subscriptionID).Scan(&exists); e != nil {
			return domain.Subscription{}, e
		}
		if !exists {
			return domain.Subscription{}, errs.ErrNotFound
		}
		return domain.Subscription{}, ErrNoPendingChange
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionPendingChangeCanceled, sub, nil); err != nil {
		return domain.Subscription{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ApplyDuePlanChange makes the subscription's scheduled plan change its plan
// when the change is due at gate (pending_plan_effective_at <= gate). The
// billing engine calls it at the period boundary, before the close reads the
// plan.
//
// Its first statement takes the row lock every writer of the plan and the
// period takes, and applies the change only if it is still due under that
// lock. The same transaction ends the open billing interval at gate, opens
// one on the new plan, and queues subscription.pending_change.applied with
// the subscription after the change, old_plan_id and applied_at. It returns
// the subscription read on that transaction. When nothing is due it writes
// and sends nothing, and OldPlanID is empty.
func (s *PostgresStore) ApplyDuePlanChange(ctx context.Context, tenantID, subscriptionID string, gate, appliedAt time.Time) (AppliedPlanChange, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return AppliedPlanChange{}, err
	}
	defer postgres.Rollback(tx)

	var oldPlan, newPlan string
	err = tx.QueryRowContext(ctx, `
		WITH due AS (
			SELECT id, plan_id FROM subscriptions
			WHERE id = $2
			  AND pending_plan_id IS NOT NULL
			  AND pending_plan_effective_at <= $1
			FOR NO KEY UPDATE
		)
		UPDATE subscriptions s
		SET plan_id = s.pending_plan_id,
		    pending_plan_id = NULL,
		    pending_plan_effective_at = NULL,
		    updated_at = $1
		FROM due
		WHERE s.id = due.id
		RETURNING due.plan_id, s.plan_id`,
		gate, subscriptionID,
	).Scan(&oldPlan, &newPlan)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AppliedPlanChange{}, fmt.Errorf("apply the scheduled plan change: %w", err)
	}
	applied := err == nil
	if applied {
		// Move the billing interval to the new plan at gate, the period
		// boundary the change was due at, also when one call closes several
		// ended periods. gate is used as given, not rounded to the day again
		// (ADR-101).
		if err := intervalChangePlan(ctx, tx, subscriptionID, gate, newPlan); err != nil {
			return AppliedPlanChange{}, err
		}
	}
	after, err := readSubTx(ctx, tx, subscriptionID)
	if err != nil {
		return AppliedPlanChange{}, fmt.Errorf("read the subscription after the plan change: %w", err)
	}
	if !applied {
		return AppliedPlanChange{Subscription: after}, nil
	}
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionPendingChangeApplied, after, map[string]any{
		"old_plan_id": oldPlan,
		"applied_at":  appliedAt.UTC(),
	}); err != nil {
		return AppliedPlanChange{}, err
	}
	if err := tx.Commit(); err != nil {
		return AppliedPlanChange{}, err
	}
	return AppliedPlanChange{Subscription: after, OldPlanID: oldPlan}, nil
}

// FindMeterConflicts: one query over the customer's active subscriptions
// other than excludeSubID and the meters their plans have ever priced,
// limited to meterIDs. pending_plan_id joins too: a scheduled change bills
// its meters from the next period boundary, so an overlap with it only
// delays the double bill.
//
// A subscription that has planID is left out: the write refuses it as a second
// subscription on the plan (refuseSecondOnPlanTx).
func (s *PostgresStore) FindMeterConflicts(ctx context.Context, tenantID, customerID, excludeSubID, planID string, meterIDs []string) ([]MeterConflict, error) {
	if len(meterIDs) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	candidates, err := json.Marshal(meterIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT m.meter_id, sub.id, sub.code
		FROM subscriptions sub
		JOIN plan_prices m
		  ON m.plan_id = sub.plan_id OR m.plan_id = sub.pending_plan_id
		WHERE sub.customer_id = $1
		  AND sub.status = 'active'
		  AND sub.id <> $2
		  AND sub.plan_id <> $4
		  AND sub.pending_plan_id IS DISTINCT FROM $4
		  AND m.meter_id IN (SELECT jsonb_array_elements_text($3::jsonb))
		ORDER BY m.meter_id, sub.code`,
		customerID, excludeSubID, string(candidates), planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var conflicts []MeterConflict
	for rows.Next() {
		var c MeterConflict
		if err := rows.Scan(&c.MeterID, &c.SubscriptionID, &c.SubscriptionCode); err != nil {
			return nil, err
		}
		conflicts = append(conflicts, c)
	}
	return conflicts, rows.Err()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// qualifiedSubCols prefixes every column in subCols with the given table
// alias, for a query that names subscriptions by an alias or joins it to a
// table with overlapping column names.
func qualifiedSubCols(alias string) string {
	var b strings.Builder
	for i, col := range splitTopLevelCommas(subCols) {
		if i > 0 {
			b.WriteString(", ")
		}
		col = strings.TrimSpace(col)
		if strings.HasPrefix(col, "COALESCE(") {
			closing := strings.IndexByte(col, ')')
			inner := col[len("COALESCE("):closing]
			parts := strings.SplitN(inner, ",", 2)
			b.WriteString("COALESCE(")
			b.WriteString(alias)
			b.WriteByte('.')
			b.WriteString(strings.TrimSpace(parts[0]))
			if len(parts) == 2 {
				b.WriteString(",")
				b.WriteString(parts[1])
			}
			b.WriteString(col[closing:])
			continue
		}
		b.WriteString(alias)
		b.WriteByte('.')
		b.WriteString(col)
	}
	return b.String()
}

func splitTopLevelCommas(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// rowScanner abstracts *sql.Row and *sql.Rows so scanSubRow works for both
// QueryRowContext and the per-row loop in QueryContext.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanSubRow scans subCols into sub. The billing_* columns compose into
// BillingFailure.
func scanSubRow(row rowScanner, sub *domain.Subscription) error {
	var failedFor, failedAt, nextAttemptAt sql.NullTime
	var failureCount int
	var lastError string
	dest := []any{
		&sub.ID, &sub.TenantID, &sub.Code, &sub.DisplayName, &sub.CustomerID,
		&sub.PlanID, &sub.PendingPlanID, &sub.PendingPlanEffectiveAt,
		&sub.Status, &sub.BillingTime, &sub.StartedAt, &sub.CanceledAt,
		&sub.CancelAtPeriodEnd,
		&sub.CurrentBillingPeriodStart,
		&sub.CurrentBillingPeriodEnd, &sub.NextBillingAt,
		&sub.BillingAnchorDay,
		&failedFor, &failureCount, &failedAt, &nextAttemptAt, &lastError,
		&sub.CreatedAt, &sub.UpdatedAt,
	}
	if err := row.Scan(dest...); err != nil {
		return err
	}
	sub.BillingFailure = composeBillingFailure(*sub, failedFor, failureCount, failedAt, nextAttemptAt, lastError)
	// Derive the read-only cancel_effective_at at the one place every read
	// scans a row, so Get, List, the scans and the API agree on when the
	// subscription cancels.
	sub.DeriveCancelEffectiveAt()
	return nil
}

// composeBillingFailure is the Go form of
// domain.SubscriptionBillingFailingSQL: the five billing_* columns become a
// BillingFailure only on a subscription that can still bill and whose record
// was saved for the due instant the row has now. Anything else is
// a stale leftover (the columns are never cleared when the due instant moves)
// and reads as nil. This is the only place Go decides whether a record is
// live, so every read path agrees; a real-Postgres test asserts it matches the
// SQL predicate row for row. (ClearBillingFailure decides it in SQL, with that
// same predicate.)
func composeBillingFailure(sub domain.Subscription, failedFor sql.NullTime, count int, failedAt, nextAttemptAt sql.NullTime, lastError string) *domain.BillingFailure {
	if !failedFor.Valid {
		return nil
	}
	if sub.Status != domain.SubscriptionActive {
		return nil
	}
	due := domain.DueInstant(sub)
	if due == nil || !due.Equal(failedFor.Time) {
		return nil
	}
	bf := newBillingFailure(count, lastError, failedAt, nextAttemptAt)
	return &bf
}

// newBillingFailure maps the saved columns of a record onto the domain type.
// It is the one mapping: the row scan uses it for a live record, and
// ClearBillingFailure for the record it just cleared, so the audit row and the
// API can never describe the same record differently.
func newBillingFailure(count int, lastError string, failedAt, nextAttemptAt sql.NullTime) domain.BillingFailure {
	bf := domain.BillingFailure{
		Attempts:    count,
		MaxAttempts: domain.MaxBillingAttempts,
		LastError:   lastError,
		FailedAt:    failedAt.Time,
		Parked:      !nextAttemptAt.Valid,
	}
	if nextAttemptAt.Valid {
		t := nextAttemptAt.Time
		bf.NextAttemptAt = &t
	}
	return bf
}

// subscriptionSort is the subscription list's ?sort keys, created_at first
// (the default). display_name is a column on subscriptions itself (subCols),
// not derived from customers. The handler refuses any other key or dir with
// a 422 (listorder).
var subscriptionSort = listorder.New(
	listorder.Key{Name: "created_at", Column: "s.created_at"},
	listorder.Key{Name: "next_billing_at", Column: "s.next_billing_at"},
	listorder.Key{Name: "status", Column: "s.status"},
	listorder.Key{Name: "display_name", Column: "s.display_name"},
	listorder.Key{Name: "name", Column: "s.display_name"},
)

// subscriptionOrderBy returns the ORDER BY clause for the subscription list,
// with an id tie-break in the same direction (see invoiceOrderBy).
func subscriptionOrderBy(sort, dir string) (string, error) {
	return subscriptionSort.OrderBy(sort, dir, "s.id")
}

func buildSubWhere(f ListFilter) (string, []any) {
	var clauses []string
	var args []any
	idx := 1

	if f.CustomerID != "" {
		clauses = append(clauses, fmt.Sprintf("s.customer_id = $%d", idx))
		args = append(args, f.CustomerID)
		idx++
	}
	if f.PlanID != "" {
		clauses = append(clauses, fmt.Sprintf("s.plan_id = $%d", idx))
		args = append(args, f.PlanID)
		idx++
	}
	if f.Status != "" {
		clauses = append(clauses, fmt.Sprintf("s.status = $%d", idx))
		args = append(args, f.Status)
		idx++
	}
	if f.Billing == ListBillingFailing {
		// The shared predicate, so the list, the due scans and the gauge
		// can never disagree about which subscriptions are failing.
		clauses = append(clauses, domain.SubscriptionBillingFailingSQL("s"))
	}
	if f.Search != "" {
		// Match the search text in display_name or code. Both columns
		// share one placeholder, since Postgres allows repeating $N, so
		// the pattern is passed once. EscapeLike makes % and _ match
		// literally, so "100%" matches only "100%".
		clauses = append(clauses, fmt.Sprintf("(s.display_name ILIKE $%d OR s.code ILIKE $%d)", idx, idx))
		args = append(args, "%"+postgres.EscapeLike(f.Search)+"%")
	}

	if len(clauses) == 0 {
		return "", args
	}
	where := " WHERE "
	for i, c := range clauses {
		if i > 0 {
			where += " AND "
		}
		where += c
	}
	return where, args
}

// StreamForExport walks EVERY subscription in the date range in ONE snapshot
// transaction. See customer.PostgresStore.StreamForExport for why an export
// takes a single snapshot instead of paging a list method (issue #475).
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(sub domain.Subscription) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Filter created_at to [from, to], each bound only when set. RLS
	// (TxTenant) scopes tenant and livemode, as in List.
	where := ""
	var args []any
	if !from.IsZero() {
		args = append(args, from)
		where += fmt.Sprintf(" AND s.created_at >= $%d", len(args))
	}
	if !to.IsZero() {
		args = append(args, to)
		where += fmt.Sprintf(" AND s.created_at <= $%d", len(args))
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+`
		FROM subscriptions s
		WHERE TRUE`+where+`
		ORDER BY s.created_at DESC, s.id DESC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return err
		}
		if err := fn(sub); err != nil {
			return err
		}
	}
	return rows.Err()
}

// CustomerSubPlanCurrencies returns the distinct (sub code, plan currency)
// pairs across the customer's active subscriptions, a scheduled plan change
// included (it bills from the next period boundary), excluding one sub id
// ("" excludes none). Backs the ADR-100 customer currency pin: one
// customer's live billing stays in one currency.
func (s *PostgresStore) CustomerSubPlanCurrencies(ctx context.Context, tenantID, customerID, excludeSubID string) ([]SubPlanCurrency, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	return s.CustomerSubPlanCurrenciesTx(ctx, tx, customerID, excludeSubID)
}

// CustomerSubPlanCurrenciesTx is CustomerSubPlanCurrencies on the caller's
// transaction.
func (s *PostgresStore) CustomerSubPlanCurrenciesTx(ctx context.Context, tx *sql.Tx, customerID, excludeSubID string) ([]SubPlanCurrency, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT sub.code, p.currency
		FROM subscriptions sub
		JOIN plans p
		  ON p.id = sub.plan_id OR p.id = sub.pending_plan_id
		WHERE sub.customer_id = $1
		  AND sub.status = 'active'
		  AND sub.id <> $2
		ORDER BY sub.code`,
		customerID, excludeSubID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SubPlanCurrency
	for rows.Next() {
		var sc SubPlanCurrency
		if err := rows.Scan(&sc.SubCode, &sc.Currency); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
