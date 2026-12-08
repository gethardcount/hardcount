package gate

import (
	"context"
	"database/sql"
	"errors"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresStore reads marks.
type PostgresStore struct{ db *postgres.DB }

// NewPostgresStore reads on db.
func NewPostgresStore(db *postgres.DB) *PostgresStore { return &PostgresStore{db: db} }

// marksSQL reads a customer's marks in one statement, so they are of one
// instant. The ledger is its newest 20 entries, not the newest one: an entry is
// dated by the request or the job that made it, so it may be dated a little
// before one that was written earlier. Each active subscription carries its
// plan's latest from_now version: that price change counts inside the running
// period (ADR-130 §4, amendment 2026-12-08), so it changes the figure. A plan
// with none adds nothing (concat_ws skips NULL). tenant_id and livemode are
// named for the index; row-level security already fences both.
var marksSQL = `
	SELECT c.id, c.status = '` + string(domain.CustomerStatusArchived) + `', c.stop_when_credit_runs_out,
		COALESCE((SELECT string_agg(newest.id, ',' ORDER BY newest.id)
		   FROM (SELECT l.id FROM customer_credit_ledger l
		          WHERE l.tenant_id = c.tenant_id AND l.customer_id = c.id
		          ORDER BY l.created_at DESC LIMIT 20) newest), ''),
		COALESCE((SELECT string_agg(concat_ws(' ', s.id, s.plan_id, s.current_billing_period_start, s.current_billing_period_end,
		     (SELECT max(v.valid_from) FROM plan_prices p JOIN plan_price_versions v ON v.price_id = p.id
		       WHERE p.tenant_id = s.tenant_id AND p.plan_id = s.plan_id AND v.from_now)), ',' ORDER BY s.id)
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
