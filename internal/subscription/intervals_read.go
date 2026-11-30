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
// the read sees every plan change committed before the lock.
//
// The rows are ordered by starts_at, then ends_at. Rows of one subscription
// never overlap, so when two rows share a start, one of them is zero-width.
// The zero-width row comes first: its ends_at equals the shared start, and
// ends_at sorts NULLS LAST.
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

// ListCustomerMeterCoverageEnds returns each meter and instant, in the open
// window (from, to), at which one of the customer's subscriptions other than
// excludeSubID stopped covering that meter. For each meter, the billing
// engine starts a subscription's usage window at the latest of these
// instants or later (ADR-012 amendment). Usage is aggregated per customer and
// meter, so without this, a subscription whose period was backdated to
// midnight would bill the usage another subscription already billed that day.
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
