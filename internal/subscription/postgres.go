package subscription

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/listorder"
	"strings"
	"time"

	"github.com/shopspring/decimal"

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

// OutboxEnqueuer enqueues an outbound webhook event inside the caller's tx,
// so the event is persisted atomically with the state change (ADR-040
// transactional outbox). Satisfied by *webhook.OutboxStore; declared
// consumer-side so this store needs no webhook import. Same seam as the
// invoice (invoice.paid / payment.succeeded) and credit (balance crossings)
// stores.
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
// carrying sub (ADR-131): the caller passes the row with its items as the
// transaction has written it. An enqueue error fails the change, so the
// change never commits without its event. No-op when the outbox is not
// wired.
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
// tx, carrying the subscription with its items as tx reads it now, and extra
// beside it. A caller that writes a subscription's change on its own tx (a
// plan change, the threshold fire) calls it after the change's last write
// to the subscription and its items, so the event shows what GET returns
// after the commit. An error fails the change. tenantID is accepted for
// symmetry with the store's other *Tx methods; RLS scoping rides the tx.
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

// readSubTx reads subscription id with its items on tx.
func readSubTx(ctx context.Context, tx *sql.Tx, id string) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM subscriptions WHERE id = $1`, id), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// finishCancelTx is the last write of every cancel writer: it retires the
// row's live-only state (retireLiveOnlyStateTx), then queues
// subscription.canceled with the row as the transaction leaves it, so the
// event shows what the API shows after the commit.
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

const subCols = `id, tenant_id, code, display_name, customer_id, status, billing_time,
	started_at, canceled_at,
	COALESCE(cancel_at_period_end, false),
	billing_threshold_amount_gte,
	current_billing_period_start, current_billing_period_end, next_billing_at,
	COALESCE(billing_anchor_day, 0),
	billing_failed_for, billing_failure_count, billing_failed_at,
	billing_next_attempt_at, COALESCE(billing_last_error,''),
	created_at, updated_at`

// itemCols reads an empty metadata object ('{}', the column default) as NULL,
// so an item with no metadata leaves the field out of the JSON.
const itemCols = `id, tenant_id, subscription_id, plan_id, quantity, NULLIF(metadata, '{}'::jsonb),
	COALESCE(pending_plan_id,''), pending_plan_effective_at, plan_changed_at,
	created_at, updated_at`

// ---------------------------------------------------------------------------
// Subscription CRUD
// ---------------------------------------------------------------------------

// Create writes a subscription plus its initial items in one transaction:
// CreateWithBill with no billFn. sub.Items is required and must be
// non-empty. The returned subscription is hydrated with the inserted items
// (including their assigned IDs).
func (s *PostgresStore) Create(ctx context.Context, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	return s.CreateWithBill(ctx, tenantID, sub, nil)
}

// CreateWithBill inserts the subscription (+ items) AND runs billFn — the
// day-1 in_advance invoice insert — in the SAME transaction, so a billing
// failure rolls the whole create back instead of silently leaving an active
// subscription with no first-period invoice. That matters because the cycle
// scheduler bills the UPCOMING period and SKIPS the just-elapsed in_advance
// segment, so a dropped day-1 invoice is a permanent revenue leak, not a
// "deferred to next cycle close" one. ADR-056 coordinator pattern; the
// external steps (tax commit + auto-charge) run post-commit via the caller's
// FinalizeOnCreateInvoice. billFn may be nil (a plain create).
func (s *PostgresStore) CreateWithBill(ctx context.Context, tenantID string, sub domain.Subscription, billFn func(tx *sql.Tx, created domain.Subscription) error) (domain.Subscription, error) {
	if len(sub.Items) == 0 {
		return domain.Subscription{}, errs.Invalid("items", "a subscription must have at least one item")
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

// createInTx inserts the subscription row and its items on the given tx (no
// commit). Shared by Create / CreateWithBill so the day-1 invoice can join the
// same transaction.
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

	err = scanSubRow(tx.QueryRowContext(ctx, `
		INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status,
			billing_time, started_at,
			current_billing_period_start, current_billing_period_end, next_billing_at,
			billing_anchor_day,
			created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13)
		RETURNING `+subCols,
		id, tenantID, sub.Code, sub.DisplayName, sub.CustomerID,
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
	if err := lockPlansTx(ctx, tx, itemPlanIDs(sub.Items)); err != nil {
		return domain.Subscription{}, err
	}

	// Insert each requested item in the same tx. The UNIQUE (subscription_id,
	// plan_id) constraint rejects duplicate plans in the same request.
	inserted := make([]domain.SubscriptionItem, 0, len(sub.Items))
	for _, it := range sub.Items {
		qty := it.Quantity
		if qty <= 0 {
			qty = 1
		}
		var stored domain.SubscriptionItem
		err := tx.QueryRowContext(ctx, `
			INSERT INTO subscription_items (tenant_id, subscription_id, plan_id, quantity, metadata, created_at, updated_at)
			VALUES ($1,$2,$3,$4,COALESCE(NULLIF($5,'')::jsonb,'{}'::jsonb),$6,$6)
			RETURNING `+itemCols,
			tenantID, sub.ID, it.PlanID, qty, string(it.Metadata), now,
		).Scan(scanItemDest(&stored)...)
		if err != nil {
			if postgres.UniqueViolationConstraint(err) != "" {
				return domain.Subscription{}, errs.AlreadyExists("plan_id",
					fmt.Sprintf("duplicate plan %q in subscription items", it.PlanID))
			}
			return domain.Subscription{}, fmt.Errorf("insert item: %w", err)
		}
		inserted = append(inserted, stored)
	}
	sub.Items = inserted
	items := make([]itemPlan, 0, len(inserted))
	for _, it := range inserted {
		items = append(items, itemPlan{itemID: it.ID, planID: it.PlanID})
	}
	if err := refuseMeterOverlapTx(ctx, tx, items); err != nil {
		return domain.Subscription{}, err
	}

	// ADR-101: a create IS the items' billable open — one interval per item
	// at the (already day-snapped) period start, same tx.
	if err := intervalOpenForItems(ctx, tx, sub, "create"); err != nil {
		return domain.Subscription{}, err
	}

	// subscription.created rides the create tx (DispatchTx subscription
	// subset, 2026-07-05) — durable iff the create commits.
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
	if err != nil {
		return domain.Subscription{}, err
	}

	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// Default 50, clamp to 100 — no-silent-fallbacks principle.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildSubWhere(filter)

	var total int
	// Plan filter needs DISTINCT so a subscription with N items matching the
	// plan isn't counted N times. The JOIN is omitted (via buildSubWhere) when
	// PlanID isn't set, so the common list path still runs without the join.
	countQuery := `SELECT COUNT(DISTINCT s.id) FROM subscriptions s` + where
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderBy, err := subscriptionOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, 0, err
	}
	query := `SELECT DISTINCT ` + qualifiedSubCols("s") + ` FROM subscriptions s` + where +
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

	// Hydrate items for each subscription. A second query per subscription is
	// acceptable on the list path at the default 50-row page size; if list
	// growth becomes hot, batch this into one IN() query.
	for i := range subs {
		if err := hydrateSubChildrenTx(ctx, tx, &subs[i]); err != nil {
			return nil, 0, err
		}
	}
	return subs, total, nil
}

// ListLiveByCustomer returns every active subscription of the customer,
// items and thresholds hydrated, in one transaction. It backs usage ingest's
// open-period read (usage.OpenPeriodReader), which runs before every event
// write, so it is one narrow read: no count, no page.
// Capped at 1000 subscriptions, far above the live ones one customer holds.
func (s *PostgresStore) ListLiveByCustomer(ctx context.Context, tenantID, customerID string) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.customer_id = $1 AND s.status = 'active'
		ORDER BY s.created_at ASC, s.id ASC LIMIT 1000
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
	_ = rows.Close()
	for i := range subs {
		if err := hydrateSubChildrenTx(ctx, tx, &subs[i]); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// CancelAtomicWithBill cancels the subscription at `at` AND runs billFn — the
// final-on-cancel invoice the caller planned — in the SAME transaction, so a
// billing failure rolls the cancel back rather than leaving a canceled sub
// with an uninvoiced partial period (a revenue leak: there is no
// final-on-cancel reconciler). ADR-056 coordinator pattern. The external
// finalize (tax commit + auto-charge) runs post-commit via the caller
// (FinalizeOnCreateInvoice). billFn
// may be nil. billFn gets the row as the flip left it; the row returned, and
// the one subscription.canceled carries, is the retired one (finishCancelTx).
//
// The first statement is a compare-and-set (ADR-115, ADR-139). It matches an
// active row only, and requires the row to still hold `expected`, the
// status, period start and next_billing_at the caller priced the bill from.
// Zero rows resolve to ErrNotFound (row gone), InvalidState "already
// terminated" (canceled, today's answer to a second cancel), or
// ErrWatermarkMoved (anything else moved; nothing was written, and the
// caller plans again from the new row).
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
		return domain.Subscription{}, ErrWatermarkMoved
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := hydrateSubChildrenTx(ctx, tx, &canceled); err != nil {
		return domain.Subscription{}, err
	}
	// ADR-101: an immediate cancel seals every open interval — at the cancel
	// instant for the common mid-period case, capped at the period end the
	// final invoice covers.
	if err := intervalCloseAllForCancel(ctx, tx, canceled, at); err != nil {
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
// schedule and its items' pending plan changes. Each cancel writer runs it
// as the last write of its transaction and returns its row. Left on the row,
// they made the API and the dashboard show a scheduled cancel (with Undo) or
// a coming plan change on a canceled subscription. A column added later that
// only a live subscription uses is cleared here too.
//
// The pending plan lives on subscription_items, so it takes a second UPDATE.
func retireLiveOnlyStateTx(ctx context.Context, tx *sql.Tx, id string) (domain.Subscription, error) {
	var sub domain.Subscription
	if err := scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET cancel_at_period_end = false
		WHERE id = $1 AND status = 'canceled'
		RETURNING `+subCols,
		id,
	), &sub); err != nil {
		return domain.Subscription{}, fmt.Errorf("clear the canceled subscription's cancel schedule: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE subscription_items
		SET pending_plan_id = NULL,
		    pending_plan_effective_at = NULL,
		    updated_at = $2
		WHERE subscription_id = $1 AND pending_plan_id IS NOT NULL`,
		id, clock.Now(ctx),
	); err != nil {
		return domain.Subscription{}, fmt.Errorf("clear the canceled subscription's pending plan changes: %w", err)
	}
	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ScheduleCancellation sets the cancel at the end of the current period,
// which the period's close carries out (FireScheduledCancellationTx). It
// returns the updated subscription with hydrated items, so the handler can
// echo the same shape it returns elsewhere, and queues
// subscription.cancel_scheduled in the same transaction.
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

	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}
	// The row carries cancel_at_period_end and the derived
	// cancel_effective_at (when the cancel lands).
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCancelScheduled, sub, nil); err != nil {
		return domain.Subscription{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ClearScheduledCancellation undoes a prior schedule and queues
// subscription.cancel_cleared in the same transaction. A row with no
// schedule is not written and returns ErrNoScheduledCancel, so only a clear
// that changed the row announces it (two racing clears: the second sees the
// cleared row). Returns errs.ErrNotFound if the subscription doesn't exist.
// Status is not checked: every cancel
// writer clears the schedule in its own transaction (retireLiveOnlyStateTx),
// and migration 192 cleared the rows earlier cancels left, so on a canceled
// subscription this changes nothing.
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

	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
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

// FireScheduledCancellationTx is the terminal cycle close (ADR-115): it runs
// on the engine's closer tx, as its FIRST statement, so the final invoice the
// engine inserts afterwards shares fate with the flip. Differs from
// CancelAtomicWithBill in that (a) it accepts the engine's close instant as
// the canceled_at timestamp, so canceled_at is the instant the close bills
// to, not when its tick ran, (b) it clears the schedule flag so a
// subsequent cycle tick is a no-op rather than a confusing re-fire attempt,
// and (c) it runs on the caller's transaction.
//
// The CAS proves `expected` (period start + watermark) as well as
// status='active': a closer that planned this terminal close from a period
// another writer has since moved (a sibling close, a cancel) writes
// nothing. Zero rows disambiguate to ErrNotFound (row gone) or
// ErrWatermarkMoved — ONE sentinel for "already canceled" and "period
// moved", because in both cases the closer's snapshot is stale and it must
// roll back and re-read; the engine's bounded retry then finds the sub
// terminated (or re-plans against the new period).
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
		return domain.Subscription{}, ErrWatermarkMoved
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}

	// ADR-101: the scheduled fire seals every open interval at the close's
	// instant, capped at the period end it fires against.
	if err := intervalCloseAllForCancel(ctx, tx, sub, at); err != nil {
		return domain.Subscription{}, err
	}

	// The engine built this close's invoice from its snapshot before the tx,
	// so the retire can run before that insert. Schedule-driven cancel:
	// subscription.canceled is queued in-tx with the schedule provenance.
	return s.finishCancelTx(ctx, tx, id, map[string]any{"canceled_by": "schedule"})
}

// WithTenantTx runs fn inside one tenant-scoped transaction: commit when fn
// returns nil, rollback otherwise. The store that owns the period state
// machine owns the coordinator tx (the same ownership rule as
// CancelAtomicWithBill): the billing engine's period closers open their tx
// here, run ClosePeriodTx / FireScheduledCancellationTx as the first
// statement, then hand the same *sql.Tx to the invoice and settings stores.
func (s *PostgresStore) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	return s.db.WithTenantTx(ctx, tenantID, fn)
}

// GetDueBilling takes two instants. now is the run's anchored wall-clock
// instant, and the billing-failure gate compares against it, so a failing
// sub's wait (ADR-119) is not stretched. dueBy is now less the invoice grace
// (ADR-120): the due instant (domain.SubscriptionDueInstantSQL, the period
// end) is admitted once it is at or before dueBy, the same instant
// billSubscription's own check uses: a scan that admitted a row the engine
// then declined would be saved as errStillDue on a healthy sub.
func (s *PostgresStore) GetDueBilling(ctx context.Context, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	// Leader-only funnel (ADR-114): the claim proves the caller's lease token
	// in its own snapshot. Outside a led tick this fails loud — never an
	// unfenced fallback.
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

	// TxBypass is used to cross tenants (scheduler-wide sweep), but the
	// caller's ctx livemode must still scope us to a single partition —
	// otherwise the per-sub TxTenant calls downstream (plan / settings
	// lookups) default to live and silently fail for test-mode
	// subs. The scheduler fans out ctx per livemode; we honour that here
	// with an explicit WHERE clause since TxBypass doesn't set app.livemode.
	//
	// exclude: subs the billing drain already attempted this run (P27). The
	// COALESCE is load-bearing: pgx sends a nil slice as NULL, and
	// NOT (id = ANY(NULL)) is NULL, which would
	// drop every row. The drain's first page always passes nil.
	//
	// Billing-failure gate (ADR-119): a sub whose saved failure is parked, or
	// whose next attempt is after this run's instant, is skipped. The filter
	// runs before the LIMIT, so failing subs no longer fill the head of every
	// oldest-first page. The same clause is in GetDueBillingForTenant.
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
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range subs {
		if err := hydrateSubChildrenTx(ctx, tx, &subs[i]); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// GetDueBillingForTenant is the operator-triggered (POST /v1/billing/run)
// counterpart to GetDueBilling, scoped to ONE tenant under RLS. Where
// GetDueBilling runs TxBypass to sweep every tenant for the wall-clock cron,
// this runs TxTenant so the subscriptions RLS policy (0020, mode-aware)
// restricts the result to the caller's own subscriptions AND livemode — the
// manual trigger can never observe or bill another tenant's subs (the pre-fix
// cross-tenant leak). FOR UPDATE SKIP LOCKED keeps a
// manual run and the concurrent wall-clock scheduler from contending on the same
// row DURING the fetch; it does NOT by itself prevent double-billing — these
// locks release when this fetch tx rolls back, before billSubscription runs.
// Exactly-once is guaranteed downstream by idx_invoices_billing_period_dedup (a
// loser's 23505 → graceful ErrAlreadyExists skip), a mechanism this path reuses
// unchanged.
//
// now and dueBy: see GetDueBilling. The manual run waits for the invoice
// grace too, or one call would close every period inside its grace.
func (s *PostgresStore) GetDueBillingForTenant(ctx context.Context, tenantID string, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 50
	}

	// No explicit tenant_id/livemode predicate: TxTenant sets app.tenant_id +
	// app.livemode and the mode-aware RLS policy scopes both. Adding them to the
	// WHERE would be redundant with — and weaker than — the policy fence.
	// exclude: see GetDueBilling (the COALESCE is load-bearing). The
	// billing-failure gate is the same clause too: a manual run honours wait
	// and park exactly as the scheduler does (ADR-119).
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
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range subs {
		if err := hydrateSubChildrenTx(ctx, tx, &subs[i]); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// ClosePeriodTx is THE period writer (ADR-115). It X-locks the row — an
// UPDATE of non-key columns takes FOR NO KEY UPDATE, and no period column is
// in a unique index (0020's key is (tenant_id, livemode, code)) — and proves
// the caller's PeriodSnapshot in the same statement: status, period start and
// next_billing_at must still equal what the caller read. Under READ COMMITTED
// a closer that blocks on another closer's lock re-evaluates this WHERE
// against the row that other closer committed, so the loser sees 0 rows and
// writes nothing; the engine rolls its tx back before any invoice exists.
//
// The billing anchor day is left as it is. A verify-only caller (the
// threshold fire) passes the row's CURRENT values: it
// must be an UPDATE, not SELECT … FOR UPDATE, so every closer shares one
// statement, one lock mode and one test — FOR UPDATE would also take the
// stronger lock that blocks the FK FOR KEY SHARE of unrelated invoice inserts.
// tenantID is accepted for symmetry with the store's other *Tx methods; RLS
// scoping rides the tx's tenant binding.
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
		return ErrWatermarkMoved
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
// Item CRUD
// ---------------------------------------------------------------------------

// lockSubscriptionRow is the first statement of every write to
// subscription_items (#1270). It locks the subscription row FOR NO KEY
// UPDATE, the mode the period closers' compare-and-swap UPDATE takes
// (ADR-115). That mode leaves the FOR KEY SHARE of an invoice insert's
// foreign-key check free.
//
// Every writer of a subscription's state takes this row first. A plan change
// (LockForItemChangeTx) takes the customer-rules lock next
// (lockCustomerRulesTx). A writer that references more than one
// plan takes them after that (lockPlansTx); item rows, billing_intervals and
// invoices come after. So a change that read the state under this lock
// (LockForItemChangeTx) has seen every item write that committed before it.
// A transaction that already holds the row (a plan change after
// LockForItemChangeTx) takes it again without waiting.
func lockSubscriptionRow(ctx context.Context, tx *sql.Tx, subscriptionID string) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM subscriptions WHERE id = $1 FOR NO KEY UPDATE`, subscriptionID).Scan(&id)
	if err == sql.ErrNoRows {
		return errs.ErrNotFound
	}
	return err
}

// lockCustomerRulesTx takes the customer-rules lock
// (postgres.LockCustomerRulesTx) on tx, then reads the customer's status.
// The read comes after the lock, so it sees an archive or unarchive that
// committed before the lock. ErrNotFound when RLS shows no such customer.
//
// Every writer of a customer-scoped rule takes this lock: a create after its
// clock read, and an item writer (LockForItemChangeTx) right after its
// subscription row. Each takes it before its plans and before any invoice,
// credit note or number.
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

// lockSubscriptionOfItem is lockSubscriptionRow for a writer that has only
// the item id. An item never moves to another subscription, so reading its
// subscription_id without a lock is safe.
func lockSubscriptionOfItem(ctx context.Context, tx *sql.Tx, itemID string) error {
	var id string
	err := tx.QueryRowContext(ctx, `
		SELECT s.id FROM subscriptions s
		 WHERE s.id = (SELECT i.subscription_id FROM subscription_items i WHERE i.id = $1)
		   FOR NO KEY UPDATE OF s`, itemID).Scan(&id)
	if err == sql.ErrNoRows {
		return errs.ErrNotFound
	}
	return err
}

// lockPlansTx takes every plan a writer will reference, in ascending id, in
// one statement (D08 §4.21). FOR KEY SHARE is the lock the foreign-key checks
// on subscription_items and billing_intervals take, so those checks then find
// it held.
//
// Without it, the checks take plans in the order the statements reach them.
// The meter-in-use guard (D05, CountSubsUsingMeterTx) locks the plans that
// list a meter FOR UPDATE in ascending id, so a writer that reached two plans
// in the other order waited on it while it waited on the writer, and
// Postgres aborted one with a deadlock error (40P01). Both now take plans in
// the same order.
//
// A writer that references more than one plan (a create with several items,
// the boundary apply of scheduled changes) calls it right after its
// subscription row and the customer-rules lock, before it locks any other
// row. D05 is the only plan lock that blocks FOR KEY SHARE, and it waits only
// for plans. Scheduling a change calls it too, though one plan is in order by
// itself.
//
// The order is the database's ORDER BY id, the one D05 uses. A plan RLS hides
// from the transaction is not locked here; its foreign-key check still
// refuses or locks it as before.
func lockPlansTx(ctx context.Context, tx *sql.Tx, planIDs []string) error {
	ids := make([]string, 0, len(planIDs))
	seen := make(map[string]bool, len(planIDs))
	for _, id := range planIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT id FROM plans WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`,
		ids,
	); err != nil {
		return fmt.Errorf("lock plans: %w", err)
	}
	return nil
}

// itemPlan is an item and the plan a write just put on it (its plan, or
// its pending plan).
type itemPlan struct{ itemID, planID string }

// refuseMeterOverlapTx is the double-billing guard (Service.rejectMeterOverlap)
// again, on the write's transaction, after the write. Each item's new plan
// must price no meter that another live item of the customer prices, its
// own subscription's other items included.
//
// Against other subscription writers this check is complete. Every writer
// that can put a new meter on one of the customer's items holds the
// customer-rules lock (lockCustomerRulesTx) from before this check until it
// commits: a create, and a service add or plan change (LockForItemChangeTx).
// So an item another writer wrote is committed and read here, or that
// writer waits for this transaction and then reads this item.
//
// The service checks before the transaction, on the plans' meters as they
// were then. A price for a new meter can commit in between: on a plan no one
// has used it runs no overlap check, and on a used plan its check cannot see
// an item that is not written yet. A price write holds its plan FOR UPDATE,
// and the writer holds the plan FOR KEY SHARE (lockPlansTx) before this
// check. So a price that committed first is read here, and one that comes
// later waits for this transaction, then sees the item and refuses the
// meter (pricing's 409 meter_overlap). A price write takes no customer
// lock. So a price added to a plan the customer already uses is not ordered
// with a subscription created at the same moment for that customer on
// another plan (ADR-130 Risks).
func refuseMeterOverlapTx(ctx context.Context, tx *sql.Tx, items []itemPlan) error {
	itemIDs := make([]string, 0, len(items))
	planIDs := make([]string, 0, len(items))
	for _, it := range items {
		if it.planID != "" {
			itemIDs = append(itemIDs, it.itemID)
			planIDs = append(planIDs, it.planID)
		}
	}
	if len(itemIDs) == 0 {
		return nil
	}
	var meterID, code string
	var sameSub bool
	err := tx.QueryRowContext(ctx, `
		SELECT pp.meter_id, s2.code, s2.id = own.id
		FROM unnest($1::text[], $2::text[]) AS n(item_id, plan_id)
		JOIN subscription_items ni ON ni.id = n.item_id
		JOIN subscriptions own ON own.id = ni.subscription_id
		JOIN plan_prices pp ON pp.plan_id = n.plan_id
		JOIN subscriptions s2 ON s2.customer_id = own.customer_id AND s2.status = 'active'
		JOIN subscription_items b ON b.subscription_id = s2.id AND b.deleted_at IS NULL AND b.id <> n.item_id
		JOIN plan_prices pb ON pb.meter_id = pp.meter_id AND (pb.plan_id = b.plan_id OR pb.plan_id = b.pending_plan_id)
		ORDER BY pp.meter_id, s2.code
		LIMIT 1`, itemIDs, planIDs).Scan(&meterID, &code, &sameSub)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check meter overlap: %w", err)
	}
	if sameSub {
		return errs.InvalidState(fmt.Sprintf(
			"this subscription already has an item billing meter %s — usage would be invoiced twice; pick a plan that does not bill it",
			meterID))
	}
	return errs.InvalidState(fmt.Sprintf(
		"subscription %q already bills meter %s for this customer — usage would be invoiced twice; cancel that subscription first, or price both plans as items on one subscription",
		code, meterID))
}

// itemPlanIDs is the plan of each item.
func itemPlanIDs(items []domain.SubscriptionItem) []string {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.PlanID)
	}
	return ids
}

// LockForItemChangeTx: see the Store interface. tenantID keys the
// customer-rules lock; RLS scoping rides the tx.
func (s *PostgresStore) LockForItemChangeTx(ctx context.Context, tx *sql.Tx, tenantID string, subscriptionID string) (domain.Subscription, error) {
	var sub domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM subscriptions WHERE id = $1 FOR NO KEY UPDATE`, subscriptionID), &sub)
	if err == sql.ErrNoRows {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Subscription{}, err
	}
	// The items are read after the customer-rules lock, so the caller's
	// checks see every change to the customer's other subscriptions that
	// committed before it.
	if _, err := lockCustomerRulesTx(ctx, tx, tenantID, sub.CustomerID); err != nil {
		return domain.Subscription{}, err
	}
	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

func (s *PostgresStore) GetItem(ctx context.Context, tenantID, itemID string) (domain.SubscriptionItem, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	defer postgres.Rollback(tx)

	var item domain.SubscriptionItem
	// deleted_at IS NULL — items an earlier release removed are hidden
	// from live reads (migration 0102). Their history is in the audit log.
	err = tx.QueryRowContext(ctx, `SELECT `+itemCols+` FROM subscription_items WHERE id = $1 AND deleted_at IS NULL`, itemID).
		Scan(scanItemDest(&item)...)
	if err == sql.ErrNoRows {
		return domain.SubscriptionItem{}, errs.ErrNotFound
	}
	return item, err
}

// SetItemPendingPlanTx schedules a plan change on an item, on the caller's
// tx: the service schedules it from the state it read under the
// subscription row lock (#1270).
func (s *PostgresStore) SetItemPendingPlanTx(ctx context.Context, tx *sql.Tx, _ string, itemID, pendingPlanID string, effectiveAt time.Time) (domain.SubscriptionItem, error) {
	if err := lockSubscriptionOfItem(ctx, tx, itemID); err != nil {
		return domain.SubscriptionItem{}, err
	}
	if err := lockPlansTx(ctx, tx, []string{pendingPlanID}); err != nil {
		return domain.SubscriptionItem{}, err
	}
	now := clock.Now(ctx)
	var stored domain.SubscriptionItem
	// deleted_at IS NULL: an item an earlier release removed is not live.
	err := tx.QueryRowContext(ctx, `
		UPDATE subscription_items
		SET pending_plan_id = $1,
		    pending_plan_effective_at = $2,
		    updated_at = $3
		WHERE id = $4 AND deleted_at IS NULL
		RETURNING `+itemCols,
		pendingPlanID, effectiveAt, now, itemID,
	).Scan(scanItemDest(&stored)...)
	if err == sql.ErrNoRows {
		return domain.SubscriptionItem{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	if err := refuseMeterOverlapTx(ctx, tx, []itemPlan{{itemID: stored.ID, planID: pendingPlanID}}); err != nil {
		return domain.SubscriptionItem{}, err
	}
	return stored, nil
}

// ClearItemPendingPlan cancels the item's scheduled plan change and queues
// subscription.pending_change.canceled in the same transaction. It writes
// only an item that still has a change scheduled, read after the
// subscription row lock that the boundary apply (ApplyDuePendingItemPlansAtomic)
// also takes: a cancel that a second cancel or the apply beat returns
// ErrNoPendingChange, writes nothing and sends nothing. ErrNotFound when the
// item is gone or removed.
func (s *PostgresStore) ClearItemPendingPlan(ctx context.Context, tenantID, itemID string) (domain.SubscriptionItem, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	defer postgres.Rollback(tx)
	if err := lockSubscriptionOfItem(ctx, tx, itemID); err != nil {
		return domain.SubscriptionItem{}, err
	}

	now := clock.Now(ctx)
	var stored domain.SubscriptionItem
	// deleted_at IS NULL: as in SetItemPendingPlanTx.
	err = tx.QueryRowContext(ctx, `
		UPDATE subscription_items
		SET pending_plan_id = NULL,
		    pending_plan_effective_at = NULL,
		    updated_at = $1
		WHERE id = $2 AND deleted_at IS NULL
		  AND pending_plan_id IS NOT NULL
		RETURNING `+itemCols,
		now, itemID,
	).Scan(scanItemDest(&stored)...)
	if errors.Is(err, sql.ErrNoRows) {
		var live bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM subscription_items WHERE id = $1 AND deleted_at IS NULL)`, itemID).Scan(&live); e != nil {
			return domain.SubscriptionItem{}, e
		}
		if !live {
			return domain.SubscriptionItem{}, errs.ErrNotFound
		}
		return domain.SubscriptionItem{}, ErrNoPendingChange
	}
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	if err := s.EnqueueEventTx(ctx, tx, tenantID, stored.SubscriptionID, domain.EventSubscriptionPendingChangeCanceled, map[string]any{
		"item_id": stored.ID,
	}); err != nil {
		return domain.SubscriptionItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.SubscriptionItem{}, err
	}
	return stored, nil
}

// duePendingItemsWhere selects a subscription's items whose scheduled plan
// change is due at $1 ($2 is the subscription id).
const duePendingItemsWhere = `subscription_id = $2
		  AND deleted_at IS NULL
		  AND pending_plan_id IS NOT NULL
		  AND pending_plan_effective_at IS NOT NULL
		  AND pending_plan_effective_at <= $1`

// ApplyDuePendingItemPlansAtomic swaps plan_id ← pending_plan_id for every
// item under the given subscription whose pending change has come due
// (pending_plan_effective_at <= now). All applicable items are updated in
// one statement. Called by the billing engine at the cycle boundary.
//
// It returns every live item of the subscription, read on the swap's
// transaction after the swap, and the changes it applied. The read runs
// under the subscription row lock, which every item writer takes, so the
// items are exactly the set the swap committed (#1620).
//
// In the same transaction it queues one subscription.pending_change.applied
// per swapped item, carrying the subscription as the swap left it, the plan
// the item left (read under the lock) and appliedAt. A stale caller that
// finds nothing due swaps and sends nothing.
func (s *PostgresStore) ApplyDuePendingItemPlansAtomic(ctx context.Context, tenantID, subscriptionID string, now, appliedAt time.Time) (AppliedPlanChanges, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return AppliedPlanChanges{}, err
	}
	defer postgres.Rollback(tx)
	if err := lockSubscriptionRow(ctx, tx, subscriptionID); err != nil {
		return AppliedPlanChanges{}, err
	}
	// The plans the due items move onto, which the UPDATE below references,
	// and the plan each item leaves, which its event names. The same
	// predicate as the UPDATE, read under the subscription row lock, so the
	// set cannot change.
	var duePlans []string
	oldPlan := map[string]string{} // item id → the plan it leaves
	if err := func() error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, plan_id, pending_plan_id FROM subscription_items
			WHERE `+duePendingItemsWhere,
			now, subscriptionID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, cur, pending string
			if err := rows.Scan(&id, &cur, &pending); err != nil {
				return err
			}
			oldPlan[id] = cur
			duePlans = append(duePlans, pending)
		}
		return rows.Err()
	}(); err != nil {
		return AppliedPlanChanges{}, fmt.Errorf("read due plan changes: %w", err)
	}
	if err := lockPlansTx(ctx, tx, duePlans); err != nil {
		return AppliedPlanChanges{}, err
	}

	// Swap every item under the subscription whose pending change is due.
	// All items move in one statement so a caller reading the result sees a
	// consistent snapshot. Other items (no pending change or pending-but-future)
	// are untouched. Items an earlier release removed are excluded: applying
	// a stale pending change to a removed row would change dead state no
	// reader bills, and demand an interval for an item whose lifetime already
	// ended.
	rows, err := tx.QueryContext(ctx, `
		UPDATE subscription_items
		SET plan_id = pending_plan_id,
		    plan_changed_at = $1,
		    pending_plan_id = NULL,
		    pending_plan_effective_at = NULL,
		    updated_at = $1
		WHERE `+duePendingItemsWhere+`
		RETURNING `+itemCols,
		now, subscriptionID,
	)
	if err != nil {
		return AppliedPlanChanges{}, err
	}
	defer func() { _ = rows.Close() }()

	var swapped []AppliedPlanChange
	for rows.Next() {
		var it domain.SubscriptionItem
		if err := rows.Scan(scanItemDest(&it)...); err != nil {
			return AppliedPlanChanges{}, err
		}
		swapped = append(swapped, AppliedPlanChange{ItemID: it.ID, OldPlanID: oldPlan[it.ID], NewPlanID: it.PlanID})
	}
	if err := rows.Err(); err != nil {
		return AppliedPlanChanges{}, err
	}
	// ADR-101: each change moves at the gate it was applied at ($now — the
	// caller's period boundary during catch-up, NOT re-snapped).
	for _, ch := range swapped {
		if err := intervalChangePlan(ctx, tx, ch.ItemID, now, ch.NewPlanID); err != nil {
			return AppliedPlanChanges{}, err
		}
	}
	after, err := readSubTx(ctx, tx, subscriptionID)
	if err != nil {
		return AppliedPlanChanges{}, fmt.Errorf("read the subscription after the swap: %w", err)
	}
	if err := s.enqueuePlanChangesApplied(ctx, tx, after, swapped, appliedAt); err != nil {
		return AppliedPlanChanges{}, err
	}
	if err := tx.Commit(); err != nil {
		return AppliedPlanChanges{}, err
	}
	return AppliedPlanChanges{Items: after.Items, Swapped: swapped}, nil
}

// enqueuePlanChangesApplied queues one subscription.pending_change.applied
// per applied change on tx. Each carries sub, read after the swap: the
// item's plan_id is the new plan, and old_plan_id the one it left.
func (s *PostgresStore) enqueuePlanChangesApplied(ctx context.Context, tx *sql.Tx, sub domain.Subscription, swapped []AppliedPlanChange, appliedAt time.Time) error {
	if s.outbox == nil {
		return nil
	}
	for _, ch := range swapped {
		if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionPendingChangeApplied, sub, map[string]any{
			"item_id":     ch.ItemID,
			"old_plan_id": ch.OldPlanID,
			"applied_at":  appliedAt.UTC(),
		}); err != nil {
			return err
		}
	}
	return nil
}

// FindMeterConflicts implements the double-billing guard's conflict scan:
// one query walks the customer's live (active) subs → live
// items → the meters their plans have ever priced, intersected with the
// candidate set. pending_plan_id joins too — a scheduled swap starts billing
// its meters at the next cycle boundary, so admitting an overlap against it
// now just defers the double-bill. Tenant scoping rides the RLS tx like
// every other reader.
func (s *PostgresStore) FindMeterConflicts(ctx context.Context, tenantID, customerID, excludeItemID string, meterIDs []string) ([]MeterConflict, error) {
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
		JOIN subscription_items si
		  ON si.subscription_id = sub.id AND si.deleted_at IS NULL
		JOIN plan_prices m
		  ON m.plan_id = si.plan_id OR m.plan_id = si.pending_plan_id
		WHERE sub.customer_id = $1
		  AND sub.status = 'active'
		  AND si.id <> $2
		  AND m.meter_id IN (SELECT jsonb_array_elements_text($3::jsonb))
		ORDER BY m.meter_id, sub.code`,
		customerID, excludeItemID, string(candidates))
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
// Billing thresholds
// ---------------------------------------------------------------------------

// SetBillingThresholds writes the (amount_gte, item_thresholds) pair onto
// the row in one transaction. Replaces the per-item threshold
// set: any item_thresholds row not in the new slice is deleted, present
// rows are upserted by primary key (subscription_item_id).
//
// Rejects a canceled row since a threshold on a terminal
// subscription has no meaning — the engine wouldn't observe it anyway,
// but the API surface should be consistent. Service layer is responsible
// for validating that every t.ItemThresholds[i].SubscriptionItemID
// belongs to this subscription.
func (s *PostgresStore) SetBillingThresholds(ctx context.Context, tenantID, id string, t domain.BillingThresholds) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	now := clock.Now(ctx)

	// Update the parent subscription columns in the same tx as the per-item
	// upserts so a partial commit can't leave amount_gte set without the
	// item rows the caller intended.
	var amountArg sql.NullInt64
	if t.AmountGTE > 0 {
		amountArg = sql.NullInt64{Int64: t.AmountGTE, Valid: true}
	}
	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET billing_threshold_amount_gte = $1,
		    updated_at = $2
		WHERE id = $3 AND status <> 'canceled'
		RETURNING `+subCols,
		amountArg, now, id,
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
		return domain.Subscription{}, errs.InvalidState(fmt.Sprintf("Spend thresholds can't be set on a %s subscription.", currentStatus))
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	// Replace the per-item set in one statement: DELETE everything not in the
	// new slice, then UPSERT each new row. This pattern preserves the
	// (subscription_item_id) PK across calls and lets idempotent re-set
	// converge to the same state without churn.
	keepIDs := make([]string, 0, len(t.ItemThresholds))
	for _, it := range t.ItemThresholds {
		keepIDs = append(keepIDs, it.SubscriptionItemID)
	}
	if len(keepIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM subscription_item_thresholds
			WHERE subscription_id = $1 AND NOT (subscription_item_id = ANY($2::text[]))
		`, id, keepIDs); err != nil {
			return domain.Subscription{}, fmt.Errorf("delete stale item thresholds: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM subscription_item_thresholds WHERE subscription_id = $1
		`, id); err != nil {
			return domain.Subscription{}, fmt.Errorf("clear item thresholds: %w", err)
		}
	}

	for _, it := range t.ItemThresholds {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO subscription_item_thresholds (subscription_id, subscription_item_id, tenant_id, usage_gte, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (subscription_item_id) DO UPDATE
			SET usage_gte = EXCLUDED.usage_gte,
			    updated_at = EXCLUDED.updated_at
		`, id, it.SubscriptionItemID, tenantID, it.UsageGTE.String(), now); err != nil {
			return domain.Subscription{}, fmt.Errorf("upsert item threshold for %s: %w", it.SubscriptionItemID, err)
		}
	}

	if err := hydrateSubChildrenTx(ctx, tx, &sub); err != nil {
		return domain.Subscription{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ClearBillingThresholds nulls the amount_gte column and deletes every
// per-item threshold row for this subscription. Idempotent — clearing on a sub with no threshold
// returns the unchanged subscription.
func (s *PostgresStore) ClearBillingThresholds(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	now := clock.Now(ctx)
	var sub domain.Subscription
	err = scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET billing_threshold_amount_gte = NULL,
		    updated_at = $1
		WHERE id = $2
		RETURNING `+subCols,
		now, id,
	), &sub)
	if err == sql.ErrNoRows {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM subscription_item_thresholds WHERE subscription_id = $1
	`, id); err != nil {
		return domain.Subscription{}, fmt.Errorf("clear item thresholds: %w", err)
	}

	// Reset BillingThresholds to nil since both amount and per-item are
	// now cleared. scanSubRow already left it nil (column became NULL),
	// but be explicit to keep hydrate from re-allocating an empty struct.
	sub.BillingThresholds = nil

	items, err := listItemsTx(ctx, tx, sub.ID)
	if err != nil {
		return domain.Subscription{}, err
	}
	sub.Items = items

	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return sub, nil
}

// ListWithThresholds returns active subscriptions in the given livemode
// partition that have at least one threshold configured
// (amount_gte set, OR at least one row in subscription_item_thresholds).
// Used by the threshold scan tick. Result is hydrated with items +
// thresholds so the caller can run the cycle math without a second
// round-trip per row.
//
// Uses TxBypass + explicit livemode filter for the same reason as
// GetDueBilling: the scheduler is cross-tenant and the per-tenant
// downstream calls (usage aggregation, plan reads) carry their own
// tenant context.
func (s *PostgresStore) ListWithThresholds(ctx context.Context, livemode bool, afterID string, limit int) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 100
	}

	// afterID is the scan's drain cursor: strictly-increasing over ORDER BY
	// s.id, so the caller pages through the WHOLE candidate set (fired subs
	// stay in the set — thresholds remain configured — hence the cursor, not
	// an offset or a shrinking predicate). "" starts from the beginning.
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.status = 'active'
		  AND s.livemode = $1
		  AND s.id > $2
		  AND (s.billing_threshold_amount_gte IS NOT NULL
		       OR EXISTS (SELECT 1 FROM subscription_item_thresholds sit WHERE sit.subscription_id = s.id))
		ORDER BY s.id ASC
		LIMIT $3
	`, livemode, afterID, limit)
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

	for i := range subs {
		if err := hydrateSubChildrenTx(ctx, tx, &subs[i]); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// hydrateSubChildrenTx hydrates a subscription's items + billing thresholds
// inside a single transaction. Replaces the historic listItemsTx + manual
// item assignment pattern at most call sites — feature additions like
// thresholds should land here, not be duplicated at every read path.
//
// Threshold hydration only runs when the row has amount_gte set OR there
// is at least one row in subscription_item_thresholds. Pure no-threshold
// subs pay one extra LEFT JOIN'd EXISTS check, which is index-supported
// (idx_subscription_item_thresholds_subscription) and effectively free.
func hydrateSubChildrenTx(ctx context.Context, tx *sql.Tx, sub *domain.Subscription) error {
	items, err := listItemsTx(ctx, tx, sub.ID)
	if err != nil {
		return err
	}
	sub.Items = items
	return hydrateThresholds(ctx, tx, sub)
}

// listItemsTx reads a subscription's items inside an existing transaction so
// callers on the hot load path don't pay a second BEGIN/COMMIT. Returns items
// ordered by created_at so item display order stays stable across requests.
func listItemsTx(ctx context.Context, tx *sql.Tx, subscriptionID string) ([]domain.SubscriptionItem, error) {
	// deleted_at IS NULL — sub.Items hydration sees the LIVE item set
	// only (migration 0102 soft-delete model). The
	// idx_subscription_items_live partial index keeps this hot.
	rows, err := tx.QueryContext(ctx, `
		SELECT `+itemCols+` FROM subscription_items
		WHERE subscription_id = $1 AND deleted_at IS NULL
		ORDER BY created_at ASC, id ASC
	`, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []domain.SubscriptionItem
	for rows.Next() {
		var it domain.SubscriptionItem
		if err := rows.Scan(scanItemDest(&it)...); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// qualifiedSubCols prefixes every column in subCols with the given table alias.
// Needed when subscriptions is JOINed against another table (e.g.
// subscription_items for filtering) with overlapping column names.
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

// scanSubRow scans subCols into sub. Handles fields that need post-processing:
// amount_gte composes into BillingThresholds, and the billing_* columns into
// BillingFailure. Per-item thresholds are hydrated separately by
// hydrateThresholds since they live in an aux table.
func scanSubRow(row rowScanner, sub *domain.Subscription) error {
	var thresholdAmountGTE sql.NullInt64
	var failedFor, failedAt, nextAttemptAt sql.NullTime
	var failureCount int
	var lastError string
	dest := []any{
		&sub.ID, &sub.TenantID, &sub.Code, &sub.DisplayName, &sub.CustomerID,
		&sub.Status, &sub.BillingTime, &sub.StartedAt, &sub.CanceledAt,
		&sub.CancelAtPeriodEnd,
		&thresholdAmountGTE,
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
	// BillingThresholds is partially populated here from the columns on the
	// row. ItemThresholds is filled in by hydrateThresholds because it lives
	// in an aux table. The struct is allocated here only when amount_gte is
	// set; for item-only thresholds hydrateThresholds allocates it.
	if thresholdAmountGTE.Valid {
		sub.BillingThresholds = &domain.BillingThresholds{
			AmountGTE:      thresholdAmountGTE.Int64,
			ItemThresholds: []domain.SubscriptionItemThreshold{},
		}
	}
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

// hydrateThresholds fills sub.BillingThresholds.ItemThresholds from the
// aux table. Called after scanSubRow on a hot read path (Get, List, the
// scan tick) when the caller wants the full threshold view. Two cases:
//
//   - sub.BillingThresholds is non-nil from scanSubRow because amount_gte
//     was set: append item rows (if any) to the existing slice.
//
//   - sub.BillingThresholds is nil because amount_gte was NULL: if any
//     item rows exist, allocate a new struct with the aux rows; otherwise
//     leave nil.
//
// Empty aux rows + NULL amount_gte means no thresholds — sub stays nil.
func hydrateThresholds(ctx context.Context, tx *sql.Tx, sub *domain.Subscription) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT subscription_item_id, usage_gte
		FROM subscription_item_thresholds
		WHERE subscription_id = $1
		ORDER BY subscription_item_id ASC
	`, sub.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var items []domain.SubscriptionItemThreshold
	for rows.Next() {
		var t domain.SubscriptionItemThreshold
		var usageGTE string
		if err := rows.Scan(&t.SubscriptionItemID, &usageGTE); err != nil {
			return err
		}
		dec, err := decimal.NewFromString(usageGTE)
		if err != nil {
			return fmt.Errorf("parse usage_gte for item %s: %w", t.SubscriptionItemID, err)
		}
		t.UsageGTE = dec
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		// No per-item thresholds. Leave existing struct as-is (which may
		// have an amount-only threshold from scanSubRow), or nil.
		return nil
	}
	if sub.BillingThresholds == nil {
		// Item-only thresholds: scanSubRow allocates the struct only when
		// amount_gte is set.
		sub.BillingThresholds = &domain.BillingThresholds{ItemThresholds: items}
		return nil
	}
	sub.BillingThresholds.ItemThresholds = items
	return nil
}

func scanItemDest(it *domain.SubscriptionItem) []any {
	return []any{
		&it.ID, &it.TenantID, &it.SubscriptionID, &it.PlanID, &it.Quantity, (*[]byte)(&it.Metadata),
		&it.PendingPlanID, &it.PendingPlanEffectiveAt, &it.PlanChangedAt,
		&it.CreatedAt, &it.UpdatedAt,
	}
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

	// Joining items only when PlanID is set keeps the common list path
	// (no plan filter) off the join entirely.
	hasPlanFilter := f.PlanID != ""

	if f.CustomerID != "" {
		clauses = append(clauses, fmt.Sprintf("s.customer_id = $%d", idx))
		args = append(args, f.CustomerID)
		idx++
	}
	if hasPlanFilter {
		clauses = append(clauses, fmt.Sprintf("si.plan_id = $%d", idx))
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
		// One placeholder reused across both columns — Postgres
		// allows repeating $N, and it keeps the pattern arg single-
		// source. Metacharacters escaped so "100%" matches literally.
		clauses = append(clauses, fmt.Sprintf("(s.display_name ILIKE $%d OR s.code ILIKE $%d)", idx, idx))
		args = append(args, "%"+postgres.EscapeLike(f.Search)+"%")
	}

	prefix := ""
	if hasPlanFilter {
		// AND si.deleted_at IS NULL — only live items count for the
		// plan filter (migration 0102 soft-delete model).
		prefix = " JOIN subscription_items si ON si.subscription_id = s.id AND si.deleted_at IS NULL"
	}

	if len(clauses) == 0 {
		return prefix, args
	}
	where := prefix + " WHERE "
	for i, c := range clauses {
		if i > 0 {
			where += " AND "
		}
		where += c
	}
	return where, args
}

// CountLiveSubsByPlan returns the number of subscriptions referencing
// the given plan whose status is not canceled. Used by
// pricing.Service.UpdatePlan (ADR-034) to gate billing-affecting
// field mutations — once any live sub attaches, the plan's base
// price / timing / meter set is frozen.
//
// "Live" excludes canceled. An active subscription qualifies because it can
// still produce future invoices and needs deterministic terms.
func (s *PostgresStore) CountLiveSubsByPlan(ctx context.Context, tenantID, planID string) (int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var count int
	err = tx.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT s.id)
		FROM subscriptions s
		JOIN subscription_items si ON si.subscription_id = s.id AND si.deleted_at IS NULL
		WHERE si.plan_id = $1
		  AND s.status <> 'canceled'
	`, planID).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// subRowWithExtra lets StreamForExport reuse scanSubRow unchanged while
// scanning EXTRA trailing columns of its own. scanSubRow owns the subscription
// column list and its dest order; duplicating that here to bolt one column on
// the end is how the export's columns drift from the API's.
type subRowWithExtra struct {
	rows  *sql.Rows
	extra []any
}

func (r subRowWithExtra) Scan(dest ...any) error {
	return r.rows.Scan(append(dest, r.extra...)...)
}

// StreamForExport walks EVERY subscription in the date range in ONE snapshot
// transaction. See customer.PostgresStore.StreamForExport for why an export
// takes a single snapshot instead of paging a list method (issue #475).
//
// plan_ids is an AGGREGATE in the query, not a second lookup per row. List
// hydrates each subscription's items with its own follow-up query, which the
// export cannot do: a second query on the same transaction while the row cursor
// is open blocks on the connection. Doing it as a correlated aggregate also
// deletes the N+1 the export was paying for a single pipe-joined string.
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(sub domain.Subscription, planIDs string) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Tenant + livemode isolation is RLS's (TxTenant), as in List.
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
		SELECT `+qualifiedSubCols("s")+`,
			COALESCE((
				SELECT string_agg(si.plan_id, '|' ORDER BY si.created_at, si.id)
				FROM subscription_items si
				WHERE si.subscription_id = s.id
			), '') AS plan_ids
		FROM subscriptions s
		WHERE TRUE`+where+`
		ORDER BY s.created_at DESC, s.id DESC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var sub domain.Subscription
		var planIDs string
		if err := scanSubRow(subRowWithExtra{rows: rows, extra: []any{&planIDs}}, &sub); err != nil {
			return err
		}
		if err := fn(sub, planIDs); err != nil {
			return err
		}
	}
	return rows.Err()
}

// CustomerSubPlanCurrencies returns the distinct (sub code, plan currency)
// pairs across the customer's non-terminal subscriptions — including pending
// plan swaps, which will bill at the next cycle boundary — excluding one sub
// id ("" excludes none). Backs the ADR-100 customer currency pin: one
// customer's live billing stays in one currency.
func (s *PostgresStore) CustomerSubPlanCurrencies(ctx context.Context, tenantID, customerID, excludeSubID string) ([]SubPlanCurrency, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT sub.code, p.currency
		FROM subscriptions sub
		JOIN subscription_items si
		  ON si.subscription_id = sub.id AND si.deleted_at IS NULL
		JOIN plans p
		  ON p.id = si.plan_id OR p.id = si.pending_plan_id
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}
