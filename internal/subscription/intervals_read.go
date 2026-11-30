package subscription

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// ListPlanIntervals reads the subscription's full billing_intervals history,
// the one record of which plan covered which stretch of time (ADR-101).
// Deliberately unwindowed: the billing reader clips in Go, and its
// missing-interval check must tell "no rows overlap this window" (a
// legitimate zero) from "no rows at all" (a writer bug).
func (s *PostgresStore) ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	return s.ListPlanIntervalsTx(ctx, tx, subscriptionID)
}

// ListPlanIntervalsTx is ListPlanIntervals on the caller's transaction. A
// cancel reads the rows on its transaction, after its compare-and-set locked
// the subscription row, and compares them with the rows it priced from
// (ADR-139). Every interval writer locks that row first, so the read sees
// every plan change committed before the lock.
//
// The rows come in start order. Rows of one subscription never overlap, so a
// row that shares its start with another is the zero-width one, and it comes
// first (ends_at sorts NULLS LAST).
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

// ListCustomerMeterCoverageEnds returns the instants in the open window
// (from, to) at which the customer's subscriptions other than excludeSubID
// stopped covering each meter. The billing engine starts a subscription's
// usage window for a meter no earlier than the latest of them (ADR-012
// amendment 2026-10-22): usage is aggregated per customer and meter, so a
// subscription whose period was backdated to midnight would otherwise bill
// the usage another subscription already billed that day.
//
// The source is billing_intervals of the other subscriptions that ended in
// the window, with a plan's meters every meter it has ever priced, as in
// FindMeterConflicts. Zero-width rows are left out (they covered nothing).
// This covers an immediate or scheduled cancel, and a plan change away.
func (s *PostgresStore) ListCustomerMeterCoverageEnds(ctx context.Context, tenantID, customerID, excludeSubID string, from, to time.Time) ([]domain.MeterCoverageEnd, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT m.meter_id, bi.ends_at
		FROM billing_intervals bi
		JOIN subscriptions sub ON sub.id = bi.subscription_id
		JOIN (SELECT DISTINCT plan_id, meter_id FROM plan_prices) m ON m.plan_id = bi.plan_id
		WHERE sub.customer_id = $1
		  AND sub.id <> $2
		  AND bi.ends_at > bi.starts_at
		  AND bi.ends_at > $3 AND bi.ends_at < $4`,
		customerID, excludeSubID, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.MeterCoverageEnd
	for rows.Next() {
		var e domain.MeterCoverageEnd
		if err := rows.Scan(&e.MeterID, &e.EndsAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
