package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// unpricedRows is the rows Home's list reads: flagged no_price or
// not_on_plan with a plan, at or after $2. The billing_status test is the
// predicate of idx_usage_events_unpriced, written the same way so the
// planner uses it. RLS filters the mode, after the index bounds the time.
const unpricedRows = `
	e.tenant_id = $1
	AND e.billing_status IN ('no_price', 'not_on_plan')
	AND e.timestamp >= $2
	AND e.plan_id IS NOT NULL`

// UnpricedPairs implements UnpricedStore.
func (s *PostgresStore) UnpricedPairs(ctx context.Context, tenantID string, since time.Time) ([]PlanMeter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT e.plan_id, e.meter_id FROM usage_events e
		WHERE`+unpricedRows, tenantID, since)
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
func (s *PostgresStore) UnpricedLines(ctx context.Context, tenantID string, since time.Time, keys map[PlanMeter][]string) ([]UnpricedLine, error) {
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
			SELECT * FROM unnest($3::text[], $4::text[], $5::text[])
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
		WHERE`+unpricedRows+`
		GROUP BY e.plan_id, e.meter_id, l.labels`, tenantID, since, plans, meters, names)
	if err != nil {
		return nil, fmt.Errorf("unpriced lines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []UnpricedLine
	for rows.Next() {
		var (
			l      UnpricedLine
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
