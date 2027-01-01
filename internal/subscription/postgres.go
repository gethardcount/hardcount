package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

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

// OutboxEnqueuer queues an outbound webhook event in the caller's transaction.
// *webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer sets where subscription.* events are queued. Each is
// queued in the transaction of the change it reports, so a crash after the
// commit cannot lose it (ADR-040). With none, as in unit tests, no event is
// queued; wired.Must stops the server from starting that way.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// enqueueLifecycle queues one event about sub, as tx saved it. An error must
// fail the change, so on a server a change is never saved without its event.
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

const subCols = `id, tenant_id, display_name, customer_id,
	COALESCE(plan_id,''),
	status,
	started_at, canceled_at,
	current_billing_period_start, current_billing_period_end,
	billing_failed_for, billing_failed_at, COALESCE(billing_last_error,''),
	created_at, updated_at`

// ---------------------------------------------------------------------------
// Subscription CRUD
// ---------------------------------------------------------------------------

// Create saves sub in a transaction of its own. Only tests call it: the server
// uses CreateOnPlanTx. sub.PlanID is required.
func (s *PostgresStore) Create(ctx context.Context, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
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
	if err := tx.Commit(); err != nil {
		return domain.Subscription{}, err
	}
	return created, nil
}

// CreateOnPlanTx implements Store. It reads the plan FOR KEY SHARE. Archiving
// the plan or changing its prices takes it FOR UPDATE, so those and this wait
// for each other, and an archived plan is always seen.
func (s *PostgresStore) CreateOnPlanTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, bool, error) {
	query, args := `SELECT id, name, status FROM plans WHERE default_for_new_customers FOR KEY SHARE`, []any{}
	if sub.PlanID != "" {
		query, args = `SELECT id, name, status FROM plans WHERE id = $1 FOR KEY SHARE`, []any{sub.PlanID}
	}
	named := sub.PlanID
	var status domain.PlanStatus
	err := tx.QueryRowContext(ctx, query, args...).Scan(&sub.PlanID, &sub.DisplayName, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows) && named == "":
		return domain.Subscription{}, false, nil
	case errors.Is(err, sql.ErrNoRows):
		return domain.Subscription{}, false, errs.Invalid("plan_id", fmt.Sprintf("plan %q not found", named))
	case err != nil:
		return domain.Subscription{}, false, fmt.Errorf("read the record's plan: %w", err)
	case status == domain.PlanArchived:
		return domain.Subscription{}, false, errs.InvalidState(fmt.Sprintf("plan %q is archived — unarchive it or pick an active plan", named))
	}
	if err := refuseStartBeforeEndTx(ctx, tx, sub); err != nil {
		return domain.Subscription{}, false, err
	}
	created, err := s.createInTx(ctx, tx, tenantID, sub)
	return created, err == nil, err
}

// createInTx inserts the subscription and its billing interval, and queues
// subscription.created, on tx.
//
// It does not check for an archived customer. MovePlan refuses one in
// WithCustomerRulesLock, and a new customer is active.
func (s *PostgresStore) createInTx(ctx context.Context, tx *sql.Tx, tenantID string, sub domain.Subscription) (domain.Subscription, error) {
	id := postgres.NewID("hc_sub")
	now := clock.Now(ctx)

	// The foreign key locks the plan FOR KEY SHARE. So a price change, which
	// locks it FOR UPDATE, commits before this or after it, never during.
	err := scanSubRow(tx.QueryRowContext(ctx, `
		INSERT INTO subscriptions (id, tenant_id, display_name, customer_id, plan_id, status,
			started_at,
			current_billing_period_start, current_billing_period_end,
			created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10)
		RETURNING `+subCols,
		id, tenantID, sub.DisplayName, sub.CustomerID, sub.PlanID,
		sub.Status, postgres.NullableTime(sub.StartedAt),
		postgres.NullableTime(sub.CurrentBillingPeriodStart),
		postgres.NullableTime(sub.CurrentBillingPeriodEnd),
		now,
	), &sub)

	// A customer has one active subscription at a time. The unique index
	// refuses a second.
	if postgres.UniqueViolationConstraint(err) == "idx_subscriptions_one_active_per_customer" {
		return domain.Subscription{}, errs.AlreadyExists("customer_id",
			"this customer already has an active plan, and a customer has one plan at a time; move them with POST /v1/customers/{id}/plan").WithCode("customer_has_plan")
	}
	if err != nil {
		return domain.Subscription{}, err
	}

	// Record from when the plan bills usage (ADR-101).
	if err := intervalOpen(ctx, tx, sub, "create"); err != nil {
		return domain.Subscription{}, err
	}

	// Queue the event in this transaction, so it is sent only if the
	// subscription is saved.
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
	query := `SELECT ` + qualifiedSubCols() + ` FROM subscriptions s` + where +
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

// ActiveByCustomer implements Store. A unique index allows one active
// subscription per customer.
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
		SELECT `+qualifiedSubCols()+` FROM subscriptions s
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

// CancelTx implements Store.
func (s *PostgresStore) CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time) (domain.Subscription, error) {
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
	// Stop billing usage at the cancel (ADR-101).
	if err := intervalCloseForCancel(ctx, tx, canceled, at); err != nil {
		return domain.Subscription{}, err
	}
	return canceled, nil
}

// EnqueueCanceledTx implements Store. It takes canceled_by from
// cancelActorLabel, as the audit row does, so the two agree on who canceled.
func (s *PostgresStore) EnqueueCanceledTx(ctx context.Context, tx *sql.Tx, canceled domain.Subscription) error {
	return s.enqueueLifecycle(ctx, tx, domain.EventSubscriptionCanceled, canceled, map[string]any{"canceled_by": cancelActorLabel(ctx)})
}

// refuseStartBeforeEndTx returns 409 concurrent_change when an earlier
// subscription of the customer ended after sub starts. The time between would
// be billed on both, because a subscription bills from its start.
//
// It happens when a request that arrived later ended the plan first. Sent
// again, this request starts later and goes through. In a move, the old plan
// ends at the instant the new one starts, which passes.
//
// A move runs in WithCustomerRulesLock, so it sees every end that committed
// first. A new customer has no earlier subscription.
func refuseStartBeforeEndTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) error {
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

// WithCustomerRulesLock implements Store.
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

// WithTenantTx runs fn in one transaction of the tenant, and commits when fn
// returns nil. billing.Engine closes a period in it: it calls ClosePeriodTx
// first, then passes tx to the other stores.
func (s *PostgresStore) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	return s.db.WithTenantTx(ctx, tenantID, fn)
}

// GetDueBilling returns up to limit active subscriptions whose period ended by
// dueBy, of every tenant in ctx's mode, oldest first. It leaves out those in
// exclude. One whose last attempt failed is listed like any other.
//
// dueBy is the run's start less INVOICE_GRACE_PERIOD (ADR-120). billing's
// billSubscription must find every subscription listed here due as well. If it
// did not, the run would save a failure (errStillDue) on a healthy
// subscription.
func (s *PostgresStore) GetDueBilling(ctx context.Context, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// Filter by mode here, because this transaction bypasses row-level
	// security. The billing job runs once for each mode. A live run that got a
	// test subscription could not read it, and its billing would fail.
	return queryDue(ctx, tx, dueBy, exclude, limit,
		"AND s.livemode = $4", livemode)
}

// queryDue returns the active subscriptions tx can see that are due by dueBy
// and not in exclude, oldest period end first. scope is one more condition,
// and scopeArgs its values, from $4 up.
//
// exclude is nil on a run's first page. pgx sends nil as NULL, and NOT (id =
// ANY(NULL)) matches no row, so the query turns NULL into an empty list.
//
// SKIP LOCKED leaves out a subscription another transaction has locked. A run
// bills one at a time, so waiting for that lock would hold up every
// subscription after it. It comes back on a later page or run.
//
// The locks end with this read, so two runs can still get the same
// subscription. ClosePeriodTx stops them from billing it twice: the run that
// loses gets ErrPeriodMoved before it writes an invoice.
func queryDue(ctx context.Context, tx *sql.Tx, dueBy time.Time, exclude []string, limit int, scope string, scopeArgs ...any) ([]domain.Subscription, error) {
	if limit <= 0 {
		limit = 50
	}
	due := domain.SubscriptionDueInstantSQL("s")
	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols()+` FROM subscriptions s
		WHERE s.status = 'active'
		  AND `+due+` <= $1
		  AND NOT (s.id = ANY(COALESCE($3::text[], '{}')))
		  `+scope+`
		ORDER BY `+due+` ASC LIMIT $2
		FOR UPDATE OF s SKIP LOCKED
	`, append([]any{dueBy, limit, exclude}, scopeArgs...)...)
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

// GetDueBillingForTenant is GetDueBilling for one tenant, for the run an
// operator starts (POST /v1/billing/run). It runs under row-level security, so
// it can never return another tenant's subscriptions.
//
// That run waits for INVOICE_GRACE_PERIOD too. Otherwise it would close
// periods whose late usage is still arriving.
func (s *PostgresStore) GetDueBillingForTenant(ctx context.Context, tenantID string, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// No scope is needed: row-level security limits the rows to the tenant and
	// mode.
	return queryDue(ctx, tx, dueBy, exclude, limit, "")
}

// ClosePeriodTx implements Store.
//
// Of two closes at once, the second waits for the first one's row lock.
// Postgres then checks its WHERE against the row the first one saved, so it
// matches nothing and returns ErrPeriodMoved.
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

// RecordBillingFailure saves why a billing attempt failed (ADR-119), over what
// an earlier attempt saved. It returns false when it wrote nothing: the
// subscription is no longer active, or its period moved on, because another
// run finished the work. That is not an error.
//
// It leaves every other column alone, updated_at too, so it never gets in the
// way of a period close.
func (s *PostgresStore) RecordBillingFailure(ctx context.Context, tenantID, id string, f BillingFailureWrite) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)

	res, err := tx.ExecContext(ctx, `
		UPDATE subscriptions s
		   SET billing_failed_for = $2,
		       billing_failed_at  = $3,
		       billing_last_error = $4
		 WHERE s.id = $1
		   AND s.status = 'active'
		   AND `+domain.SubscriptionDueInstantSQL("s")+` = $2
	`, id, f.DueSeen, f.FailedAt, f.LastError)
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

// ---------------------------------------------------------------------------
// Plan writers
// ---------------------------------------------------------------------------

// lockCustomerRulesTx takes the customer-rules lock on tx
// (postgres.LockCustomerRulesTx), then reads the customer's status. Reading
// after the lock means it sees an archive that committed first. It returns
// ErrNotFound when there is no such customer.
//
// Without the lock, two requests at once could each pass their checks and both
// commit:
//
//   - a move and an archive: an archived customer with a subscription that
//     still bills;
//   - a move and a change of billing profile: invoices in a currency the
//     profile does not use.
//
// Take it before the locks on a plan, an invoice, a credit note or the invoice
// number.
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

// qualifiedSubCols is subCols with "s." before each column, for a query that
// reads subscriptions AS s.
func qualifiedSubCols() string {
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
			b.WriteString("s.")
			b.WriteString(strings.TrimSpace(parts[0]))
			if len(parts) == 2 {
				b.WriteString(",")
				b.WriteString(parts[1])
			}
			b.WriteString(col[closing:])
			continue
		}
		b.WriteString("s.")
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

// rowScanner is a *sql.Row or *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanSubRow scans subCols into sub.
func scanSubRow(row rowScanner, sub *domain.Subscription) error {
	var failedFor, failedAt sql.NullTime
	var lastError string
	dest := []any{
		&sub.ID, &sub.TenantID, &sub.DisplayName, &sub.CustomerID,
		&sub.PlanID,
		&sub.Status, &sub.StartedAt, &sub.CanceledAt,
		&sub.CurrentBillingPeriodStart,
		&sub.CurrentBillingPeriodEnd,
		&failedFor, &failedAt, &lastError,
		&sub.CreatedAt, &sub.UpdatedAt,
	}
	if err := row.Scan(dest...); err != nil {
		return err
	}
	sub.BillingFailure = composeBillingFailure(*sub, failedFor, failedAt, lastError)
	return nil
}

// composeBillingFailure returns the saved billing failure, or nil when it no
// longer counts: the subscription cannot bill any more, or its period moved on
// since the failure. Nothing clears the columns then, so this check is needed
// on every read.
//
// domain.SubscriptionBillingFailingSQL is the same rule in SQL. Change both
// together; a test on Postgres compares them.
func composeBillingFailure(sub domain.Subscription, failedFor, failedAt sql.NullTime, lastError string) *domain.BillingFailure {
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
	return &domain.BillingFailure{LastError: lastError, FailedAt: failedAt.Time}
}

// subscriptionSort holds the ?sort keys of the subscription list. The first,
// created_at, is the default. The handler refuses any other key with a 422.
var subscriptionSort = listorder.New(
	listorder.Key{Name: "created_at", Column: "s.created_at"},
	listorder.Key{Name: "current_billing_period_end", Column: "s.current_billing_period_end"},
	listorder.Key{Name: "status", Column: "s.status"},
	listorder.Key{Name: "display_name", Column: "s.display_name"},
	listorder.Key{Name: "name", Column: "s.display_name"},
)

// subscriptionOrderBy returns the list's ORDER BY. It ends with the ID, so
// rows with the same value keep one order across pages.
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
		// Use the same condition as composeBillingFailure, so the list shows
		// exactly the subscriptions whose answer carries a failure.
		clauses = append(clauses, domain.SubscriptionBillingFailingSQL("s"))
	}
	if f.Search != "" {
		// Search in the name and the ID. EscapeLike makes % and _ plain
		// characters.
		clauses = append(clauses, fmt.Sprintf("(s.display_name ILIKE $%d OR s.id ILIKE $%d)", idx, idx))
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

// CustomerPlanCurrency returns the name and the currency of the customer's
// plan, or the zero value when they have none. A billing profile and a manual
// invoice must be in that currency (ADR-100).
func (s *PostgresStore) CustomerPlanCurrency(ctx context.Context, tenantID, customerID string) (SubPlanCurrency, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return SubPlanCurrency{}, err
	}
	defer postgres.Rollback(tx)
	return s.CustomerPlanCurrencyTx(ctx, tx, customerID)
}

// CustomerPlanCurrencyTx is CustomerPlanCurrency on the caller's transaction.
func (s *PostgresStore) CustomerPlanCurrencyTx(ctx context.Context, tx *sql.Tx, customerID string) (SubPlanCurrency, error) {
	var sc SubPlanCurrency
	err := tx.QueryRowContext(ctx, `
		SELECT p.name, p.currency
		FROM subscriptions sub
		JOIN plans p
		  ON p.id = sub.plan_id
		WHERE sub.customer_id = $1
		  AND sub.status = 'active'`,
		customerID).Scan(&sc.PlanName, &sc.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return SubPlanCurrency{}, nil
	}
	return sc, err
}
