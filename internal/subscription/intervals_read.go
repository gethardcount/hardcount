package subscription

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// ListPlanIntervals reads every billing_intervals row of the subscription,
// the one record of which plan covered which stretch of time (ADR-101). It
// reads no time window on purpose. The billing reader clips the rows to its
// window in Go, and its missing-interval check must tell two cases apart:
//   - no rows overlap the window: a legitimate zero;
//   - no rows at all: a writer bug.
func (s *PostgresStore) ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	return s.ListPlanIntervalsTx(ctx, tx, subscriptionID)
}

// ListPlanIntervalsTx is ListPlanIntervals on the caller's transaction. A
// cancel reads the rows on its transaction, after its compare-and-set on the
// PeriodSnapshot locked the subscription row, and compares them with the rows
// it priced from (ADR-139). Every interval writer locks that row first, so
// the read sees every interval write committed before the lock.
//
// The rows are ordered by starts_at, then ends_at (NULL last). Rows of one
// subscription never overlap, so two rows share a start only when one is
// zero-width; its ends_at is that start, so it sorts first.
func (s *PostgresStore) ListPlanIntervalsTx(ctx context.Context, tx *sql.Tx, subscriptionID string) ([]domain.PlanInterval, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT plan_id, starts_at, ends_at
		FROM billing_intervals
		WHERE subscription_id = $1
		ORDER BY starts_at, ends_at`, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var intervals []domain.PlanInterval
	for rows.Next() {
		var iv domain.PlanInterval
		if err := rows.Scan(&iv.PlanID, &iv.StartsAt, &iv.EndsAt); err != nil {
			return nil, err
		}
		intervals = append(intervals, iv)
	}
	return intervals, rows.Err()
}

// ListCustomerRecordsInWindow returns the customer's active subscription and
// every other one whose plan covered part of [from, to): a billing interval
// of non-zero width that overlaps it. Customer usage over a window rates
// each of them, so an ended plan's usage counts too.
//
// A canceled subscription's open interval counts as ending at canceled_at.
// Every cancel closes it, and no release is known to leave one open; the
// bound keeps a row left open from being counted past the cancel.
func (s *PostgresStore) ListCustomerRecordsInWindow(ctx context.Context, tenantID, customerID string, from, to time.Time) ([]domain.Subscription, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+qualifiedSubCols("s")+`
		FROM subscriptions s
		WHERE s.customer_id = $1
		  AND (s.status = 'active' OR EXISTS (
			SELECT 1 FROM billing_intervals bi
			WHERE bi.subscription_id = s.id
			  AND bi.starts_at < $3
			  AND COALESCE(bi.ends_at, s.canceled_at, 'infinity') > GREATEST(bi.starts_at, $2)))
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
