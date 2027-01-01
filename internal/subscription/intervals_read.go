package subscription

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// coverageOf returns the query for one subscription's coverage
// (domain.Coverage): the time its plan bills usage, from its billing_intervals
// rows. subscriptionID is the SQL expression for its ID. The query gives one
// row:
//
//   - starts_at: the earliest start of a row that is not empty;
//   - ends_at: NULL while a row is open, else the latest end of a row that is
//     not empty;
//   - n: how many rows there are. With none, the subscription has no coverage.
//
// A row whose end is its start is empty and bills nothing, so it moves neither
// end. If all are empty, so is the coverage, at the latest end.
//
// A subscription can have several rows, from releases where it could change
// plan. They are read as one span, billed at plan_id. Migration 00312 made
// sure that is right for time not invoiced yet. In time already invoiced, a gap
// between two rows counts as covered too. Only an estimate of a past window
// reads that (ADR-101).
func coverageOf(subscriptionID string) string {
	return `
		SELECT COALESCE(min(bi.starts_at) FILTER (WHERE bi.ends_at IS NULL OR bi.ends_at > bi.starts_at), max(bi.ends_at)) AS starts_at,
		       CASE WHEN bool_or(bi.ends_at IS NULL) THEN NULL
		            ELSE COALESCE(max(bi.ends_at) FILTER (WHERE bi.ends_at > bi.starts_at), max(bi.ends_at)) END AS ends_at,
		       count(*) AS n
		FROM billing_intervals bi
		WHERE bi.subscription_id = ` + subscriptionID
}

// Coverage returns the time the subscription's plan bills its usage
// (coverageOf). The bool is false when it has no billing_intervals row.
func (s *PostgresStore) Coverage(ctx context.Context, tenantID, subscriptionID string) (domain.Coverage, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Coverage{}, false, err
	}
	defer postgres.Rollback(tx)
	var (
		start sql.NullTime
		end   sql.NullTime
		n     int
	)
	if err := tx.QueryRowContext(ctx, coverageOf("$1"), subscriptionID).Scan(&start, &end, &n); err != nil {
		return domain.Coverage{}, false, err
	}
	if n == 0 {
		return domain.Coverage{}, false, nil
	}
	c := domain.Coverage{Start: start.Time}
	if end.Valid {
		c.End = &end.Time
	}
	return c, true, nil
}

// ListCustomerRecordsInWindow returns the customer's active subscription, and
// every other one whose coverage overlaps [from, to). So usage on a plan that
// has ended counts too.
func (s *PostgresStore) ListCustomerRecordsInWindow(ctx context.Context, tenantID, customerID string, from, to time.Time) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols()+`
		FROM subscriptions s
		CROSS JOIN LATERAL (`+coverageOf("s.id")+`) c
		WHERE s.customer_id = $1
		  AND (s.status = 'active' OR (c.n > 0
			AND c.starts_at < $3
			AND COALESCE(c.ends_at, 'infinity') > GREATEST(c.starts_at, $2)))
		ORDER BY s.created_at, s.id`,
		customerID, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.Subscription
	for rows.Next() {
		var sub domain.Subscription
		if err := scanSubRow(rows, &sub); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}
