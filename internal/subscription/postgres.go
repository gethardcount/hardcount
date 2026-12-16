package subscription

import (
	"context"
	"database/sql"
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

// ---------------------------------------------------------------------------
// Column sets
// ---------------------------------------------------------------------------

const subCols = `id, tenant_id, code, display_name, customer_id,
	COALESCE(plan_id,''),
	status,
	started_at, canceled_at,
	current_billing_period_start, current_billing_period_end,
	billing_failed_for, billing_failure_count, billing_failed_at,
	billing_next_attempt_at, COALESCE(billing_last_error,''),
	created_at, updated_at`

// ---------------------------------------------------------------------------
// Subscription CRUD
// ---------------------------------------------------------------------------

// Create writes sub, with the code and name it carries, in a transaction of
// its own. It takes the customer-rules lock before the insert, as every
// create does. It is the tests' writer of a record: production creates one
// through CreateOnPlanTx, for a customer create or a move. sub.PlanID is
// required.
func (s *PostgresStore) Create(ctx context.Context, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	if sub.PlanID == "" {
		return domain.Subscription{}, errs.Required("plan_id")
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, err
	}
	defer postgres.Rollback(tx)

	if err := postgres.LockCustomerRulesTx(ctx, tx, tenantID, sub.CustomerID); err != nil {
		return domain.Subscription{}, err
	}
	created, err := s.createInTx(ctx, tx, tenantID, sub)
	if err != nil {
		return domain.Subscription{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return created, nil
}

// CreateOnPlanTx: see the Store interface. It takes the customer-rules lock
// first, then reads the plan FOR KEY SHARE (ADR-130 §8). On a move the
// transaction already holds the lock, and this second take does not wait. An
// archive of the plan or a price write on it holds the plan FOR UPDATE: this
// read waits for it and sees its status and latest_from_now_at, and it waits
// for this transaction in turn.
func (s *PostgresStore) CreateOnPlanTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, bool, error) {
	if err := postgres.LockCustomerRulesTx(ctx, tx, tenantID, sub.CustomerID); err != nil {
		return domain.Subscription{}, false, err
	}
	query, args := `SELECT id, name, status, latest_from_now_at FROM plans WHERE default_for_new_customers FOR KEY SHARE`, []any{}
	if sub.PlanID != "" {
		query, args = `SELECT id, name, status, latest_from_now_at FROM plans WHERE id = $1 FOR KEY SHARE`, []any{sub.PlanID}
	}
	named := sub.PlanID
	var status domain.PlanStatus
	var fromNowAt sql.NullTime
	err := tx.QueryRowContext(ctx, query, args...).Scan(&sub.PlanID, &sub.DisplayName, &status, &fromNowAt)
	switch {
	case errors.Is(err, sql.ErrNoRows) && named == "":
		return domain.Subscription{}, false, nil
	case errors.Is(err, sql.ErrNoRows):
		return domain.Subscription{}, false, errs.Invalid("plan_id", fmt.Sprintf("plan %q not found", named))
	case err != nil:
		return domain.Subscription{}, false, fmt.Errorf("read the record's plan: %w", err)
	case status == domain.PlanArchived:
		return domain.Subscription{}, false, errs.InvalidState(fmt.Sprintf("plan %q is archived — unarchive it or pick an active plan", named))
	case fromNowAt.Valid && sub.StartedAt != nil && fromNowAt.Time.After(*sub.StartedAt):
		// Refuse a record that starts before the plan's latest from_now
		// change. That change's tie check (pricing's inForceTx) reads only
		// active subscriptions, so it missed this one, and at this record's
		// start a price the change ties with may still be in force (ADR-130
		// §4). The start is the request's time, read once when it arrived,
		// so the client sends the request again.
		return domain.Subscription{}, false, errs.InvalidState(
			"the plan's prices changed from now while this request ran; send the request again").WithCode("concurrent_change")
	}
	if err := refuseStartBeforeEndTx(ctx, tx, sub); err != nil {
		return domain.Subscription{}, false, err
	}
	created, err := s.createInTx(ctx, tx, tenantID, sub)
	return created, err == nil, err
}

// createInTx inserts the subscription row and its billing interval, and
// queues subscription.created, on tx without committing, so the caller's
// other writes share the transaction. A record with no code takes its id as
// its code: a plan set by a customer create or a move names none.
//
// The caller holds the customer-rules lock: Create and CreateOnPlanTx take
// it first. An archived customer never gets here: a move refuses one under
// that lock (MovePlan), and a customer create inserted the customer active.
func (s *PostgresStore) createInTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	id := postgres.NewID("hc_sub")
	now := clock.Now(ctx)
	if sub.Code == "" {
		sub.Code = id
	}

	// The plan's foreign-key check takes the plan FOR KEY SHARE, so a price
	// write on it (which holds it FOR UPDATE) commits before or after this
	// create, never during (ADR-130 §4).
	err := scanSubRow(tx.QueryRowContext(ctx, `
		INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status,
			started_at,
			current_billing_period_start, current_billing_period_end,
			created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11)
		RETURNING `+subCols,
		id, tenantID, sub.Code, sub.DisplayName, sub.CustomerID, sub.PlanID,
		sub.Status, postgres.NullableTime(sub.StartedAt),
		postgres.NullableTime(sub.CurrentBillingPeriodStart),
		postgres.NullableTime(sub.CurrentBillingPeriodEnd),
		now,
	), &sub)

	// A customer has one plan at a time: migration 00283's unique index on
	// active subscriptions refuses a second one, in this transaction.
	switch postgres.UniqueViolationConstraint(err) {
	case "":
	case "idx_subscriptions_one_active_per_customer":
		return domain.Subscription{}, errs.AlreadyExists("customer_id",
			"this customer already has an active plan, and a customer has one plan at a time; move them with POST /v1/customers/{id}/plan").WithCode("customer_has_plan")
	default:
		return domain.Subscription{}, errs.AlreadyExists("code",
			fmt.Sprintf("subscription code %q already exists", sub.Code))
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	// Open the subscription's first billing interval at its start, on the
	// same tx (ADR-101).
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

// ActiveByCustomer returns the customer's active subscription. A customer has
// at most one (migration 00283's unique index). found is false when they have
// none.
func (s *PostgresStore) ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Subscription{}, false, err
	}
	defer postgres.Rollback(tx)
	return s.ActiveByCustomerTx(ctx, tx, customerID)
}

// ActiveByCustomerTx is ActiveByCustomer on the caller's transaction.
func (s *PostgresStore) ActiveByCustomerTx(ctx context.Context, tx *sql.Tx, customerID string) (sub domain.Subscription, found bool, err error) {
	err = scanSubRow(tx.QueryRowContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.customer_id = $1 AND s.status = 'active'
	`, customerID), &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Subscription{}, false, nil
	}
	if err != nil {
		return domain.Subscription{}, false, err
	}
	return sub, true, nil
}

// CancelTx: see the Store interface. billFn gets the row as the cancel
// UPDATE left it, which is also the row returned and the one
// subscription.canceled carries. The final invoice's collection runs after
// the commit, in the caller's CollectFinalInvoice (ADR-056).
func (s *PostgresStore) CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	var canceled domain.Subscription
	err := scanSubRow(tx.QueryRowContext(ctx, `
		UPDATE subscriptions
		SET status = 'canceled', canceled_at = $1, updated_at = $1
		WHERE id = $2
		  AND status = 'active'
		  AND current_billing_period_start IS NOT DISTINCT FROM $3
		  AND current_billing_period_end   IS NOT DISTINCT FROM $4
		RETURNING `+subCols,
		at, id, expected.Start, expected.End,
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
	// ADR-101: a cancel closes the open interval at the cancel
	// instant, no later than the end of the period the final invoice covers.
	if err := intervalCloseForCancel(ctx, tx, canceled, at); err != nil {
		return domain.Subscription{}, err
	}
	if billFn != nil {
		if err := billFn(tx, canceled); err != nil {
			return domain.Subscription{}, err
		}
	}
	// Queue subscription.canceled with the row as the cancel left it.
	// canceled_by comes from cancelActorLabel, the rule the ADR-090 audit
	// row in this transaction uses, so the webhook and the audit row agree
	// on who canceled.
	if err := s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCanceled, canceled, map[string]any{"canceled_by": cancelActorLabel(ctx)}); err != nil {
		return domain.Subscription{}, err
	}
	return canceled, nil
}

// refuseStartBeforeEndTx refuses sub with 409 concurrent_change when a
// record of its customer ended after sub starts: an end that arrived after
// this request committed first. Sent again, the request has a later instant
// and goes through. The caller holds the customer-rules lock, so every end
// that committed first is seen.
//
// Why: the usage windows rest on it. sub's windows open at its start
// (intervalOpen), and nothing else keeps them off an earlier record's time:
// a start before an end would bill the time between them on both records.
// The end a move writes has the new record's start, and passes.
func refuseStartBeforeEndTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) error {
	if sub.StartedAt == nil {
		return nil
	}
	var lastEnd sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT max(canceled_at) FROM subscriptions WHERE customer_id = $1`, sub.CustomerID,
	).Scan(&lastEnd); err != nil {
		return fmt.Errorf("read the customer's last plan end: %w", err)
	}
	if lastEnd.Valid && lastEnd.Time.After(*sub.StartedAt) {
		return errs.InvalidState(fmt.Sprintf(
			"the customer's plan ended at %s, after this request arrived; send the request again",
			lastEnd.Time.UTC().Format(time.RFC3339Nano))).WithCode("concurrent_change")
	}
	return nil
}

// WithCustomerRulesLock: see the Store interface.
func (s *PostgresStore) WithCustomerRulesLock(ctx context.Context, tenantID, customerID string, fn func(tx *sql.Tx, status domain.CustomerStatus) error) error {
	return s.db.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		status, err := lockCustomerRulesTx(ctx, tx, tenantID, customerID)
		if errors.Is(err, errs.ErrNotFound) {
			return errs.NotFound("customer")
		}
		if err != nil {
			return err
		}
		return fn(tx, status)
	})
}

// WithTenantTx runs fn inside one tenant-scoped transaction: commit when fn
// returns nil, rollback otherwise. The period close (billing.Engine) opens
// its transaction here. It runs ClosePeriodTx as the first statement, then
// passes the same *sql.Tx to the invoice and settings stores. This store
// opens it because it owns the subscription's period columns.
func (s *PostgresStore) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	return s.db.WithTenantTx(ctx, tenantID, fn)
}

// GetDueBilling returns up to limit active subscriptions, across every
// tenant in ctx's livemode, that are due by dueBy and not in exclude, oldest
// period end first. Only the replica holding the billing lease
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
	//   - FOR UPDATE OF s SKIP LOCKED: see GetDueBillingForTenant.
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+` FROM subscriptions s
		WHERE s.status = 'active'
		  AND s.livemode = $1
		  AND `+domain.SubscriptionDueInstantSQL("s")+` <= $7
		  AND `+domain.SubscriptionBillingGateSQL("s", "$2")+`
		  AND leader_fence($4, $5)
		  AND NOT (s.id = ANY(COALESCE($6::text[], '{}')))
		ORDER BY `+domain.SubscriptionDueInstantSQL("s")+` ASC LIMIT $3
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
// FOR UPDATE SKIP LOCKED leaves out a subscription that another transaction
// holds at this read: the other run's period close, a plan's end, or a holder
// that never finishes. A run bills one subscription at a time, so without it
// that subscription's period close would wait for the holder, and every
// subscription after it would wait too, up to the close's time limit. Left
// out, it comes back on a later page or run. It does not prevent double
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
		ORDER BY `+domain.SubscriptionDueInstantSQL("s")+` ASC LIMIT $2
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
// period start and period end only while status, period start and period
// end still equal expected, the PeriodSnapshot the caller read. It is the
// one statement that moves a subscription's period (ADR-115). No row
// matched: ErrPeriodMoved, or ErrNotFound when the row is gone.
//
// The UPDATE locks the row FOR NO KEY UPDATE, as an UPDATE does when no
// column it sets is in a unique index (the key from migration 0020 is
// (tenant_id, livemode, code)). Under READ COMMITTED, a second period close
// that waits on this lock re-checks the WHERE against the row the first one
// committed. It matches no row and writes nothing, and the engine rolls back
// its transaction before any invoice exists.
//
// The tx carries the tenant's RLS scope.
func (s *PostgresStore) ClosePeriodTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, periodStart, periodEnd time.Time) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		   SET current_billing_period_start = $1,
		       current_billing_period_end   = $2,
		       updated_at                   = $3
		 WHERE id = $4
		   AND status = $5
		   AND current_billing_period_start IS NOT DISTINCT FROM $6
		   AND current_billing_period_end   IS NOT DISTINCT FROM $7
	`, periodStart, periodEnd, clock.Now(ctx), id,
		string(expected.Status), expected.Start, expected.End)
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
// billing_* columns: never status or the period,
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
// (postgres.LockCustomerRulesTx) on tx, then reads the customer's status,
// for WithCustomerRulesLock. The read comes after the lock, so it sees an
// archive or unarchive that committed before the lock. ErrNotFound when RLS
// shows no such customer.
//
// A create takes the lock after it reads the clock and before it locks its
// plan (CreateOnPlanTx); a move or end of a plan takes it here, before any
// invoice, credit note or invoice number; a customer update and a
// billing-profile write take it too. The harm
// it prevents: a create and an archive, or a create and a billing-profile
// write, for one customer at once would each pass its check and both commit,
// leaving a subscription that bills an archived customer, or invoices in a
// currency the profile does not use.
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
		&sub.PlanID,
		&sub.Status, &sub.StartedAt, &sub.CanceledAt,
		&sub.CurrentBillingPeriodStart,
		&sub.CurrentBillingPeriodEnd,
		&failedFor, &failureCount, &failedAt, &nextAttemptAt, &lastError,
		&sub.CreatedAt, &sub.UpdatedAt,
	}
	if err := row.Scan(dest...); err != nil {
		return err
	}
	sub.BillingFailure = composeBillingFailure(*sub, failedFor, failureCount, failedAt, nextAttemptAt, lastError)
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
	listorder.Key{Name: "current_billing_period_end", Column: "s.current_billing_period_end"},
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

// CustomerPlanCurrency returns the code of the customer's active
// subscription and its plan's currency, the zero value when they have no
// plan. Backs the ADR-100 currency checks of a billing profile and a manual
// invoice.
func (s *PostgresStore) CustomerPlanCurrency(ctx context.Context, tenantID, customerID string) (SubPlanCurrency, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return SubPlanCurrency{}, err
	}
	defer postgres.Rollback(tx)
	return s.CustomerPlanCurrencyTx(ctx, tx, customerID)
}

// CustomerPlanCurrencyTx is CustomerPlanCurrency on the caller's
// transaction. Migration 00283's unique index allows one active row at most.
func (s *PostgresStore) CustomerPlanCurrencyTx(ctx context.Context, tx *sql.Tx, customerID string) (SubPlanCurrency, error) {
	var sc SubPlanCurrency
	err := tx.QueryRowContext(ctx, `
		SELECT sub.code, p.currency
		FROM subscriptions sub
		JOIN plans p
		  ON p.id = sub.plan_id
		WHERE sub.customer_id = $1
		  AND sub.status = 'active'`,
		customerID).Scan(&sc.SubCode, &sc.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return SubPlanCurrency{}, nil
	}
	return sc, err
}
