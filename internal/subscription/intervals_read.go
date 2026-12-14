package subscription

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// coverageOf is the query that reads one subscription's coverage
// (domain.Coverage) from its billing_intervals rows, for the subscription
// whose id is the SQL expression subscriptionID. It returns one row:
//   - starts_at: the earliest start of a row that is not empty;
//   - ends_at: NULL while a row is open, else the latest end of a row that
//     is not empty;
//   - n: the number of rows. With none, the subscription has no coverage.
//
// A row a cancel or migration 00311 left empty bills nothing, so it moves
// neither end. When every row is empty, the coverage is empty, at the
// latest end.
//
// The subscription's plan, plan_id, bills all of it. In an active
// subscription's time not invoiced yet, migration 00312 refused a row on
// another plan and one that starts after the later of the period start and
// started_at, and no release is known to have left a gap there. A gap in
// invoiced time reads as covered; only an estimate reads it (ADR-101).
func coverageOf(subscriptionID string) string {
	return `
		SELECT COALESCE(min(bi.starts_at) FILTER (WHERE bi.ends_at IS NULL OR bi.ends_at > bi.starts_at), max(bi.ends_at)) AS starts_at,
		       CASE WHEN bool_or(bi.ends_at IS NULL) THEN NULL
		            ELSE COALESCE(max(bi.ends_at) FILTER (WHERE bi.ends_at > bi.starts_at), max(bi.ends_at)) END AS ends_at,
		       count(*) AS n
		FROM billing_intervals bi
		WHERE bi.subscription_id = ` + subscriptionID
}

// Coverage reads the subscription's coverage: the time its plan bills its
// usage (coverageOf). ok is false when the subscription has no
// billing_intervals row at all.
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

// ListCustomerRecordsInWindow returns the customer's active subscription and
// every other one whose coverage (coverageOf) overlaps [from, to) for a
// time that is not empty. Customer usage over a window rates each of them,
// so an ended plan's usage counts too.
func (s *PostgresStore) ListCustomerRecordsInWindow(ctx context.Context, tenantID, customerID string, from, to time.Time) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+`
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
