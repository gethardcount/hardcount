package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// unpricedRows is the rows a read of r takes: flagged no_price or
// not_on_plan with a plan, in r by event time ($2, $3) or by arrival. The
// billing_status test is the predicate of idx_usage_events_unpriced (event
// time) and idx_usage_events_unpriced_arrived (arrival), written the same
// way so the planner uses them. RLS filters the mode, after the index
// bounds the time.
func unpricedRows(r UnpricedRange) string {
	at := "e.timestamp"
	if r.ByArrival {
		at = "e.ingested_at"
	}
	return `
	e.tenant_id = $1
	AND e.billing_status IN ('no_price', 'not_on_plan')
	AND e.plan_id IS NOT NULL
	AND ` + at + ` >= $2
	AND ($3::timestamptz IS NULL OR ` + at + ` < $3)`
}

// UnpricedPairs implements UnpricedStore.
func (s *PostgresStore) UnpricedPairs(ctx context.Context, tenantID string, r UnpricedRange) ([]PlanMeter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT e.plan_id, e.meter_id FROM usage_events e
		WHERE`+unpricedRows(r), tenantID, r.Since, nullableTime(r.Before))
	if err != nil {
		return nil, fmt.Errorf("unpriced plans and meters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PlanMeter
	for rows.Next() {
		var pm PlanMeter
		if err := rows.Scan(&pm.PlanID, &pm.MeterID); err != nil {
			return nil, err
		}
		out = append(out, pm)
	}
	return out, rows.Err()
}

// UnpricedLines implements UnpricedStore. A row's labels are those of its
// plan and meter's keys that its properties carry, with the values as
// sent. Rows of a plan and meter missing from keys are left out.
func (s *PostgresStore) UnpricedLines(ctx context.Context, tenantID string, r UnpricedRange, keys map[PlanMeter][]string) ([]domain.UnpricedUsageLine, error) {
	var plans, meters, names []string
	for pm, ks := range keys {
		b, err := json.Marshal(append([]string{}, ks...))
		if err != nil {
			return nil, err
		}
		plans, meters, names = append(plans, pm.PlanID), append(meters, pm.MeterID), append(names, string(b))
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		WITH keyed (plan_id, meter_id, names) AS (
			SELECT * FROM unnest($4::text[], $5::text[], $6::text[])
		)
		SELECT e.plan_id, e.meter_id, l.labels,
			SUM(e.quantity), COUNT(*), COUNT(DISTINCT e.customer_id), MIN(e.timestamp),
			COALESCE(SUM(e.provider_cost_micros), 0),
			COUNT(*) FILTER (WHERE e.provider_cost_micros IS NULL)
		FROM usage_events e
		JOIN keyed k ON k.plan_id = e.plan_id AND k.meter_id = e.meter_id
		CROSS JOIN LATERAL (
			SELECT COALESCE(jsonb_object_agg(n, e.properties -> n), '{}'::jsonb) AS labels
			FROM jsonb_array_elements_text(k.names::jsonb) n
			WHERE e.properties ? n
		) l
		WHERE`+unpricedRows(r)+`
		GROUP BY e.plan_id, e.meter_id, l.labels`, tenantID, r.Since, nullableTime(r.Before), plans, meters, names)
	if err != nil {
		return nil, fmt.Errorf("unpriced lines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.UnpricedUsageLine
	for rows.Next() {
		var (
			l      domain.UnpricedUsageLine
			micros decimal.Decimal
		)
		if err := rows.Scan(&l.PlanID, &l.MeterID, propertiesScanner{&l.Labels},
			&l.Quantity, &l.Events, &l.Customers, &l.FirstAt, &micros, &l.EventsWithoutCost); err != nil {
			return nil, err
		}
		if l.Labels == nil {
			l.Labels = map[string]any{}
		}
		l.ProviderCostCents = micros.Shift(-4)
		out = append(out, l)
	}
	return out, rows.Err()
}

// UnpricedReportsDue implements UnpricedReportStore. It reads every account
// at once, so it skips RLS and names the mode itself.
func (s *PostgresStore) UnpricedReportsDue(ctx context.Context, now time.Time) (time.Time, []UnpricedReportDue, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return time.Time{}, nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return time.Time{}, nil, err
	}
	defer postgres.Rollback(tx)
	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		return time.Time{}, nil, err
	}
	to := unpricedReportTo(now, dbNow)
	rows, err := tx.QueryContext(ctx, `
		SELECT id, reported_to, first_at FROM (
			SELECT t.id, r.reported_to, (
				SELECT MIN(e.ingested_at) FROM usage_events e
				WHERE e.tenant_id = t.id AND e.livemode = $1
				AND e.billing_status IN ('no_price', 'not_on_plan')
				AND e.plan_id IS NOT NULL
				AND e.ingested_at >= COALESCE(r.reported_to, '-infinity')
				AND e.ingested_at < $2
			) AS first_at
			FROM tenants t
			LEFT JOIN usage_unpriced_reports r ON r.tenant_id = t.id AND r.livemode = $1
		) due
		WHERE first_at IS NOT NULL
		ORDER BY id`, live, to)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("unpriced reports due: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []UnpricedReportDue
	for rows.Next() {
		var (
			d       UnpricedReportDue
			mark    sql.NullTime
			firstAt time.Time
		)
		if err := rows.Scan(&d.TenantID, &mark, &firstAt); err != nil {
			return time.Time{}, nil, err
		}
		d.From = firstAt.Truncate(time.Hour)
		if mark.Valid {
			d.From, d.ReportedTo = mark.Time, &mark.Time
		}
		out = append(out, d)
	}
	return to, out, rows.Err()
}

// ClaimUnpricedReport implements UnpricedReportStore. The upsert inserts the
// mark, or moves it only when it still holds was. When another run moved it
// first, or inserted it first, the upsert writes no row and this returns
// false.
func (s *PostgresStore) ClaimUnpricedReport(ctx context.Context, tenantID string, was *time.Time, to time.Time, queue func(*sql.Tx) error) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO usage_unpriced_reports (tenant_id, reported_to) VALUES ($1, $2)
		ON CONFLICT (tenant_id, livemode) DO UPDATE SET reported_to = EXCLUDED.reported_to
		WHERE usage_unpriced_reports.reported_to = $3`, tenantID, to, postgres.NullableTime(was))
	if err != nil {
		return false, fmt.Errorf("claim unpriced report: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if queue != nil {
		if err := queue(tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// nullableTime is t as a query argument: NULL when zero.
func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
