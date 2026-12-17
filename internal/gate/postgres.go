package gate

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresStore reads marks, and keeps the warning marks of gate.Warner.
type PostgresStore struct{ db *postgres.DB }

// NewPostgresStore reads on db.
func NewPostgresStore(db *postgres.DB) *PostgresStore { return &PostgresStore{db: db} }

// marksSQL reads a customer's marks in one statement, so they are of one
// instant. The ledger is its newest 20 entries, not the newest one: an expiry
// is dated when its grant expired, so it may be dated before entries written
// earlier. Expiries can share a date: a credit return writes one for each
// expired grant it restores, all at the return's instant. The id breaks such
// ties, so two reads of the same ledger list the same 20 entries, and the
// gate does not take a tie for a change. Each active subscription carries the
// instant of its plan's latest from_now version (plans.latest_from_now_at,
// kept by the price writer): that price change counts inside the running
// period, so it changes the figure. A plan with none adds nothing (concat_ws
// skips NULL). tenant_id and livemode are named for the index; row-level
// security already fences both.
var marksSQL = `
	SELECT c.id, c.status = '` + string(domain.CustomerStatusArchived) + `', c.stop_when_credit_runs_out,
		COALESCE((SELECT string_agg(newest.id, ',' ORDER BY newest.id)
		   FROM (SELECT l.id FROM customer_credit_ledger l
		          WHERE l.tenant_id = c.tenant_id AND l.customer_id = c.id
		          ORDER BY l.created_at DESC, l.id DESC LIMIT 20) newest), ''),
		COALESCE((SELECT string_agg(concat_ws(' ', s.id, s.plan_id, s.current_billing_period_start, s.current_billing_period_end,
		     (SELECT pl.latest_from_now_at FROM plans pl WHERE pl.id = s.plan_id)), ',' ORDER BY s.id)
		   FROM subscriptions s
		  WHERE s.tenant_id = c.tenant_id AND s.customer_id = c.id AND s.status = '` + string(domain.SubscriptionActive) + `'), ''),
		COALESCE((SELECT string_agg(concat_ws(' ', i.id, i.amount_due_cents), ',' ORDER BY i.id)
		   FROM ` + domain.CustomerDrawsPendingSQL("c.tenant_id", "c.id") + `), '')
	FROM customers c
	WHERE c.tenant_id = $1 AND c.livemode = $2 AND c.external_id = $3`

// Marks: see MarksReader.
func (s *PostgresStore) Marks(ctx context.Context, tenantID, externalID string) (Marks, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return Marks{}, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return Marks{}, err
	}
	defer postgres.Rollback(tx)
	var m Marks
	err = tx.QueryRowContext(ctx, marksSQL, tenantID, livemode, externalID).
		Scan(&m.CustomerID, &m.Archived, &m.Gated, &m.Ledger, &m.Subscriptions, &m.Draws)
	if errors.Is(err, sql.ErrNoRows) {
		return Marks{}, errs.ErrNotFound
	}
	return m, err
}

// Level is an account's warning level, in each currency's minor units.
type Level struct {
	TenantID string
	Cents    int64
}

// Levels lists the accounts that set a warning level
// (credit_balance_low_threshold_cents). It reads every account, so it runs
// outside row-level security.
func (s *PostgresStore) Levels(ctx context.Context) ([]Level, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT tenant_id, credit_balance_low_threshold_cents FROM tenant_settings
		WHERE credit_balance_low_threshold_cents IS NOT NULL ORDER BY tenant_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Level
	for rows.Next() {
		var l Level
		if err := rows.Scan(&l.TenantID, &l.Cents); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Candidate is a customer whose figure may have crossed the account's level.
type Candidate struct {
	CustomerID, ExternalID string
	// Warned: credit.balance_low was sent and nothing has cleared it since.
	Warned bool
}

// Candidates lists the active customers who once held credit and whose usage
// or ledger moved after since, or whose credit expired between since and
// until, in ctx's mode. Usage is found by the time its event carries, which
// the caller sets: an event dated before since is not found, and the customer
// is read at their next row. An expiry lowers the figure at expires_at,
// before the sweep writes its entry.
func (s *PostgresStore) Candidates(ctx context.Context, tenantID string, since, until time.Time) ([]Candidate, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, c.external_id, c.credit_low_warned_at IS NOT NULL
		FROM customers c
		WHERE c.tenant_id = $1 AND c.livemode = $2 AND c.status = '`+string(domain.CustomerStatusActive)+`'
		  AND c.id IN (
			SELECT customer_id FROM usage_events WHERE tenant_id = $1 AND livemode = $2 AND "timestamp" > $3
			UNION
			SELECT customer_id FROM customer_credit_ledger WHERE tenant_id = $1 AND livemode = $2 AND created_at > $3
			UNION
			SELECT customer_id FROM customer_credit_ledger
			 WHERE tenant_id = $1 AND livemode = $2 AND entry_type = 'grant' AND consumed_cents < amount_cents
			   AND expires_at > $3 AND expires_at < $4)
		  AND EXISTS (SELECT 1 FROM customer_credit_ledger g
		               WHERE g.tenant_id = c.tenant_id AND g.customer_id = c.id AND g.entry_type = 'grant')
		ORDER BY c.id`, tenantID, livemode, since, until)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.CustomerID, &c.ExternalID, &c.Warned); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Warn sets the customer's warning mark (credit_low_warned_at; not the
// gate's marks) and runs send on the same transaction, so the event is
// queued once per crossing whatever restarts or takes over. It does neither,
// and reports false, when the mark is already set, when the customer never
// held credit in currency, or when this process no longer leads the
// credit_warning job. That last check is leader_fence: the job's lease
// carries a token that rises with every takeover, and the write applies
// only while this process's token is still the lease's.
func (s *PostgresStore) Warn(ctx context.Context, tenantID, customerID, currency string, send func(*sql.Tx) error) (bool, error) {
	token, err := leader.Fence(ctx, leader.RoleCreditWarning)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE customers SET credit_low_warned_at = now()
		WHERE tenant_id = $1 AND id = $2 AND credit_low_warned_at IS NULL
		  AND EXISTS (SELECT 1 FROM customer_credit_ledger g
		               WHERE g.tenant_id = $1 AND g.customer_id = $2 AND g.currency = $3 AND g.entry_type = 'grant')
		  AND leader_fence($4, $5)`,
		tenantID, customerID, currency, string(leader.RoleCreditWarning), token)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := send(tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// Rearm clears the customer's warning mark, so the next crossing is sent.
// Like Warn, it writes nothing once this process no longer leads the job.
func (s *PostgresStore) Rearm(ctx context.Context, tenantID, customerID string) error {
	token, err := leader.Fence(ctx, leader.RoleCreditWarning)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE customers SET credit_low_warned_at = NULL
		WHERE tenant_id = $1 AND id = $2 AND credit_low_warned_at IS NOT NULL AND leader_fence($3, $4)`,
		tenantID, customerID, string(leader.RoleCreditWarning), token); err != nil {
		return err
	}
	return tx.Commit()
}
