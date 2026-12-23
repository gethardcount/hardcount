package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db *postgres.DB
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) Ingest(ctx context.Context, tenantID string, event domain.UsageEvent) (domain.UsageEvent, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	defer postgres.Rollback(tx)

	event, err = ingestOneTx(ctx, tx, tenantID, event)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.UsageEvent{}, err
	}
	return event, nil
}

// IngestBatch writes the events in one transaction (Store). inserted holds
// the indexes of the events it wrote, and deduped counts those already
// stored, a key repeated inside the batch included.
func (s *PostgresStore) IngestBatch(ctx context.Context, tenantID string, events []domain.UsageEvent) (inserted []int, deduped int, err error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	for i, event := range events {
		_, err := ingestOneTx(ctx, tx, tenantID, event)
		switch {
		case errors.Is(err, errDuplicateKey):
			deduped++
		case err != nil:
			return nil, 0, fmt.Errorf("event[%d]: %w", i, err)
		default:
			inserted = append(inserted, i)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return inserted, deduped, nil
}

// GetByIdempotencyKey returns the event stored under key, with the
// billing_status it was stored with, or errs.ErrNotFound.
func (s *PostgresStore) GetByIdempotencyKey(ctx context.Context, tenantID, key string) (domain.UsageEvent, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	defer postgres.Rollback(tx)

	var event domain.UsageEvent
	err = tx.QueryRowContext(ctx, `
		SELECT `+eventColumns+`
		FROM usage_events WHERE idempotency_key = $1`, key,
	).Scan(eventDest(&event)...)
	if err == sql.ErrNoRows {
		return domain.UsageEvent{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.UsageEvent{}, err
	}
	return event, nil
}

// eventColumns are the columns an answer about one event needs. eventDest
// scans them.
const eventColumns = `id, tenant_id, customer_id, meter_id,
	quantity, properties, COALESCE(idempotency_key,''), timestamp,
	billing_status, COALESCE(plan_id,''),
	provider_cost_micros, COALESCE(provider_cost_source,'')`

func eventDest(ev *domain.UsageEvent) []any {
	return []any{&ev.ID, &ev.TenantID, &ev.CustomerID, &ev.MeterID,
		&ev.Quantity, propertiesScanner{&ev.Dimensions},
		&ev.IdempotencyKey, &ev.Timestamp,
		&ev.BillingStatus, &ev.PlanID,
		&ev.ProviderCostMicros, &ev.ProviderCostSource}
}

// errDuplicateKey means an event with this key is already stored, so nothing
// was written.
var errDuplicateKey = errs.AlreadyExists("", "duplicate key")

// ingestOneTx inserts one event in the caller's transaction. Every event goes
// through it. It returns errDuplicateKey when the key is already stored; ON
// CONFLICT DO NOTHING keeps the transaction usable, where a unique violation
// would end it. The caller sets BillingStatus and PlanID first
// (Service.flag).
func ingestOneTx(ctx context.Context, tx *sql.Tx, tenantID string, event domain.UsageEvent) (domain.UsageEvent, error) {
	id := postgres.NewID("hc_evt")

	props, err := propertiesJSON(event.Dimensions)
	if err != nil {
		return domain.UsageEvent{}, err
	}

	// The INSERT also stores what the event cost at the provider, so a later
	// change to the rates does not change it. In micro-dollars, with where it
	// came from in provider_cost_source:
	//   - observed: the caller gave the cost ($9);
	//   - table: a provider_cost_rates row matched. A rate for the exact
	//     model name (model_raw) wins over one for the price list's name
	//     (model);
	//   - not_applicable: the event lacks a provider, a token type or a model;
	//   - NULL: no rate matched, or the cost is too large to store. The
	//     margin report counts these as unresolved. The event is still
	//     billed.
	//
	// Rates store provider and token_type in lower case, so the event's are
	// lower-cased to compare. The model is compared as sent.
	err = tx.QueryRowContext(ctx, `
		WITH rate AS (
			SELECT r.unit_cost_cents
			FROM provider_cost_rates r
			WHERE r.tenant_id = $2
			  AND r.provider = lower($6::jsonb->>'provider')
			  AND r.token_type = lower($6::jsonb->>'token_type')
			  AND r.model IN ($6::jsonb->>'model_raw', $6::jsonb->>'model')
			ORDER BY (r.model IS NOT DISTINCT FROM $6::jsonb->>'model_raw') DESC
			LIMIT 1
		), stamp AS (
			SELECT micros FROM (
				SELECT ROUND(unit_cost_cents * $5 * 10000) AS micros FROM rate
			) c
			WHERE micros BETWEEN -9223372036854775808 AND 9223372036854775807
		)
		INSERT INTO usage_events (id, tenant_id, customer_id, meter_id,
			quantity, properties, idempotency_key, timestamp,
			billing_status, plan_id,
			provider_cost_micros, provider_cost_source)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $10, $11,
			CASE
				WHEN $9::BIGINT IS NOT NULL THEN $9::BIGINT
				WHEN (SELECT COUNT(*) FROM stamp) = 1
					THEN (SELECT micros FROM stamp)::BIGINT
			END,
			CASE
				WHEN $9::BIGINT IS NOT NULL THEN 'observed'
				WHEN $6::jsonb->>'provider' IS NULL
				  OR $6::jsonb->>'token_type' IS NULL
				  OR ($6::jsonb->>'model' IS NULL AND $6::jsonb->>'model_raw' IS NULL)
					THEN 'not_applicable'
				WHEN (SELECT COUNT(*) FROM stamp) = 1 THEN 'table'
			END
		ON CONFLICT (tenant_id, livemode, idempotency_key) DO NOTHING
		RETURNING `+eventColumns+`
	`, id, tenantID, event.CustomerID, event.MeterID,
		event.Quantity,
		props, postgres.NullableString(event.IdempotencyKey),
		event.Timestamp,
		// $9: the provider's cost the caller gave, or NULL.
		event.ProviderCostMicros,
		// $10 and $11: set by Service.flag.
		event.BillingStatus, postgres.NullableString(event.PlanID),
	).Scan(eventDest(&event)...)

	// No row back means the key was already stored.
	if err == sql.ErrNoRows {
		return domain.UsageEvent{}, fmt.Errorf("%w: idempotency_key %q", errDuplicateKey, event.IdempotencyKey)
	}
	if err != nil {
		return domain.UsageEvent{}, err
	}
	return event, nil
}

// List returns one page of the events the filter matches, newest first, and
// how many match in all. Events of the same instant are ordered by ID, so
// the order is always the same.
func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.UsageEvent, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// The API always sends a limit (respond.ParsePage).
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}

	where, args := buildUsageWhere(filter)

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, limit, filter.Offset)
	query := `SELECT id, tenant_id, customer_id, meter_id,
		quantity, properties, COALESCE(idempotency_key,''), timestamp,
		provider_cost_micros, COALESCE(provider_cost_source,'')
		FROM usage_events` + where +
		fmt.Sprintf(` ORDER BY timestamp DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args))

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var events []domain.UsageEvent
	for rows.Next() {
		var e domain.UsageEvent
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CustomerID, &e.MeterID,
			&e.Quantity, propertiesScanner{&e.Dimensions},
			&e.IdempotencyKey, &e.Timestamp,
			&e.ProviderCostMicros, &e.ProviderCostSource); err != nil {
			return nil, 0, err
		}
		events = append(events, e)
	}
	return events, total, rows.Err()
}

// Aggregate returns totals over every event the filter matches, for each
// meter and in all. It ignores Limit and Offset.
func (s *PostgresStore) Aggregate(ctx context.Context, filter ListFilter) (Aggregate, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return Aggregate{}, err
	}
	defer postgres.Rollback(tx)

	where, args := buildUsageWhere(filter)

	var agg Aggregate
	err = tx.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(quantity), 0),
			COUNT(DISTINCT meter_id),
			COUNT(DISTINCT customer_id)
		FROM usage_events`+where, args...,
	).Scan(&agg.TotalEvents, &agg.TotalUnits, &agg.ActiveMeters, &agg.ActiveCustomers)
	if err != nil {
		return Aggregate{}, fmt.Errorf("aggregate totals: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT meter_id, COALESCE(SUM(quantity), 0), COUNT(*), COUNT(DISTINCT customer_id), MAX(quantity)
		FROM usage_events`+where+`
		GROUP BY meter_id
		ORDER BY 2 DESC, meter_id`, args...)
	if err != nil {
		return Aggregate{}, fmt.Errorf("aggregate by_meter: %w", err)
	}
	defer func() { _ = rows.Close() }()

	index := map[string]int{}
	for rows.Next() {
		var m MeterTotal
		if err := rows.Scan(&m.MeterID, &m.Total, &m.Events, &m.Customers, &m.Peak); err != nil {
			return Aggregate{}, err
		}
		m.Daily = []DailyValue{}
		index[m.MeterID] = len(agg.ByMeter)
		agg.ByMeter = append(agg.ByMeter, m)
	}
	if err := rows.Err(); err != nil {
		return Aggregate{}, err
	}
	_ = rows.Close()
	if agg.ByMeter == nil {
		agg.ByMeter = []MeterTotal{}
		return agg, nil
	}

	loc := "UTC"
	if filter.DayLoc != nil {
		loc = filter.DayLoc.String()
	}
	dayArgs := append(append([]any{}, args...), loc)
	tzParam := fmt.Sprintf("$%d", len(dayArgs))
	days, err := tx.QueryContext(ctx, `
		SELECT to_char(timestamp AT TIME ZONE `+tzParam+`, 'YYYY-MM-DD') AS d, meter_id, SUM(quantity)
		FROM usage_events`+where+`
		GROUP BY 1, meter_id
		ORDER BY 1`, dayArgs...)
	if err != nil {
		return Aggregate{}, fmt.Errorf("aggregate daily: %w", err)
	}
	defer func() { _ = days.Close() }()
	for days.Next() {
		var meterID string
		var d DailyValue
		if err := days.Scan(&d.Date, &meterID, &d.Value); err != nil {
			return Aggregate{}, err
		}
		if i, ok := index[meterID]; ok {
			agg.ByMeter[i].Daily = append(agg.ByMeter[i].Daily, d)
		}
	}
	if err := days.Err(); err != nil {
		return Aggregate{}, err
	}
	return agg, nil
}

// AggregateForBillingPeriod sums a customer's events by meter (Store).
func (s *PostgresStore) AggregateForBillingPeriod(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) (map[string]decimal.Decimal, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	result := make(map[string]decimal.Decimal)
	if len(meterIDs) == 0 {
		return result, nil
	}

	// Name tenant_id even though row-level security already limits the read.
	// Postgres cannot use the security rule to search an index, and every
	// index on usage_events starts with tenant_id. Without this, the query
	// reads every tenant's events.
	rows, err := tx.QueryContext(ctx, `
		SELECT meter_id, COALESCE(SUM(quantity), 0)
		FROM usage_events
		WHERE tenant_id = $1 AND customer_id = $2
		  AND timestamp >= $3 AND timestamp < $4
		  AND meter_id = ANY($5::text[])
		GROUP BY meter_id
	`, tenantID, customerID, from, to, meterIDs)
	if err != nil {
		return nil, fmt.Errorf("aggregate meters: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var meterID string
		var total decimal.Decimal
		if err := rows.Scan(&meterID, &total); err != nil {
			return nil, fmt.Errorf("aggregate meters: %w", err)
		}
		// Keep a sum below zero, from corrections larger than the usage:
		// billing charges 0 for it and records it.
		if !total.IsZero() {
			result[meterID] = total
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("aggregate meters: %w", err)
	}
	return result, nil
}

// AggregateDailyBuckets sums a customer's events by UTC day and meter
// (Store).
func (s *PostgresStore) AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if len(meterIDs) == 0 {
		return nil, nil
	}

	// tenant_id is named for the index, as in AggregateForBillingPeriod.
	rows, err := tx.QueryContext(ctx, `
		SELECT date_trunc('day', timestamp AT TIME ZONE 'UTC') AS bucket_start,
		       meter_id,
		       COALESCE(SUM(quantity), 0) AS qty
		FROM usage_events
		WHERE tenant_id = $1
		  AND customer_id = $2
		  AND timestamp >= $3
		  AND timestamp < $4
		  AND meter_id = ANY($5::text[])
		GROUP BY 1, 2
	`, tenantID, customerID, from, to, meterIDs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []DailyBucketRow
	for rows.Next() {
		var row DailyBucketRow
		if err := rows.Scan(&row.BucketStart, &row.MeterID, &row.Quantity); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// AggregateClaims sums a customer's events of one meter, one quantity for
// each claim (Store). Each event goes to the first claim that matches it, so
// none is counted twice. Every caller must pass the claims in the same order,
// domain.ClaimOrder: most labels first.
func (s *PostgresStore) AggregateClaims(
	ctx context.Context,
	tenantID, customerID, meterID string,
	claims []domain.UsageClaim,
	from, to time.Time,
) ([]domain.ClaimedUsage, error) {
	// Only the public cost page has a memo on ctx (AggregationMemo). Building
	// an invoice always reads the table.
	if memo, ok := ctx.Value(aggregationMemoKey{}).(*AggregationMemo); ok {
		return memo.through(aggregationMemoKeyFor(tenantID, customerID, meterID, claims, from, to), func() ([]domain.ClaimedUsage, error) {
			return s.aggregateClaims(ctx, tenantID, customerID, meterID, claims, from, to)
		})
	}
	return s.aggregateClaims(ctx, tenantID, customerID, meterID, claims, from, to)
}

func (s *PostgresStore) aggregateClaims(
	ctx context.Context,
	tenantID, customerID, meterID string,
	claims []domain.UsageClaim,
	from, to time.Time,
) ([]domain.ClaimedUsage, error) {
	if claims == nil {
		claims = []domain.UsageClaim{}
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return nil, fmt.Errorf("aggregate claims: marshal claims: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// WITH ORDINALITY keeps the claims in the order given. The result comes
	// back in that order too, with the events no claim took last.
	rows, err := tx.QueryContext(ctx, `
		WITH claims AS (
			SELECT c->>'price_id' AS price_id,
			       c->'match'     AS match,
			       ord
			FROM jsonb_array_elements($6::jsonb) WITH ORDINALITY AS t(c, ord)
		),
		claimed AS (
			SELECT e.quantity, c.price_id, c.ord
			FROM usage_events e
			LEFT JOIN LATERAL (
				SELECT price_id, ord
				FROM claims
				WHERE e.properties @> claims.match
				ORDER BY ord
				LIMIT 1
			) c ON TRUE
			WHERE e.tenant_id   = $1
			  AND e.meter_id    = $2
			  AND e.customer_id = $3
			  AND e.timestamp  >= $4
			  AND e.timestamp  <  $5
		)
		SELECT COALESCE(price_id, ''), COALESCE(SUM(quantity), 0)
		FROM claimed
		GROUP BY price_id
		ORDER BY MIN(ord) NULLS LAST
	`, tenantID, meterID, customerID, from, to, string(claimsJSON))
	if err != nil {
		return nil, fmt.Errorf("aggregate claims: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.ClaimedUsage
	for rows.Next() {
		var r domain.ClaimedUsage
		if err := rows.Scan(&r.PriceID, &r.Quantity); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func buildUsageWhere(f ListFilter) (string, []any) {
	var clauses []string
	var args []any
	idx := 1

	// tenant_id is named for the index, as in AggregateForBillingPeriod.
	if f.TenantID != "" {
		clauses = append(clauses, fmt.Sprintf("tenant_id = $%d", idx))
		args = append(args, f.TenantID)
		idx++
	}
	if f.CustomerID != "" {
		clauses = append(clauses, fmt.Sprintf("customer_id = $%d", idx))
		args = append(args, f.CustomerID)
		idx++
	}
	if f.MeterID != "" {
		clauses = append(clauses, fmt.Sprintf("meter_id = $%d", idx))
		args = append(args, f.MeterID)
		idx++
	}
	if f.From != nil {
		clauses = append(clauses, fmt.Sprintf("timestamp >= $%d", idx))
		args = append(args, *f.From)
		idx++
	}
	if f.To != nil {
		clauses = append(clauses, fmt.Sprintf("timestamp < $%d", idx))
		args = append(args, *f.To)
		idx++
	}
	if len(f.Dimensions) > 0 {
		// @> keeps an event that has every one of these labels, and it can
		// use the index on properties.
		doc, _ := json.Marshal(f.Dimensions)
		clauses = append(clauses, fmt.Sprintf("properties @> $%d::jsonb", idx))
		args = append(args, string(doc))
	}

	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// propertiesJSON encodes an event's labels for the properties column. Prices
// match on them, so a failure is an error: an event stored without its labels
// could be billed at the wrong price.
func propertiesJSON(props map[string]any) (string, error) {
	if len(props) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(props)
	if err != nil {
		return "", fmt.Errorf("marshal usage_event.properties: %w", err)
	}
	return string(b), nil
}

// propertiesScanner reads a JSONB column into a map.
type propertiesScanner struct{ dst *map[string]any }

func (s propertiesScanner) Scan(src any) error {
	if src == nil {
		*s.dst = nil
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("unsupported scan type for properties: %T", src)
	}
	if len(raw) == 0 {
		*s.dst = nil
		return nil
	}
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("unmarshal usage_event.properties: %w", err)
	}
	*s.dst = m
	return nil
}

// StreamForExport calls fn for every event from from to to, both included,
// newest first. It is one query in one transaction, so an event that arrives
// during a long export cannot shift the rows and make one appear twice.
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(domain.UsageEvent) error) error {
	return s.StreamForExportFiltered(ctx, tenantID, from, to, ExportFilter{}, fn)
}

// ExportFilter limits an export to one customer, one meter, or events with
// every one of the labels. An empty field does not filter.
type ExportFilter struct {
	CustomerID string
	MeterID    string
	Dimensions map[string]any
}

// StreamForExportFiltered is StreamForExport with a filter.
func (s *PostgresStore) StreamForExportFiltered(ctx context.Context, tenantID string, from, to time.Time, f ExportFilter, fn func(domain.UsageEvent) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Row-level security limits the rows to the tenant and mode.
	where := "WHERE timestamp >= $1 AND timestamp <= $2"
	args := []any{from, to}
	if f.CustomerID != "" {
		args = append(args, f.CustomerID)
		where += fmt.Sprintf(" AND customer_id = $%d", len(args))
	}
	if f.MeterID != "" {
		args = append(args, f.MeterID)
		where += fmt.Sprintf(" AND meter_id = $%d", len(args))
	}
	if len(f.Dimensions) > 0 {
		doc, err := json.Marshal(f.Dimensions)
		if err != nil {
			return fmt.Errorf("export dimensions: %w", err)
		}
		args = append(args, string(doc))
		where += fmt.Sprintf(" AND properties @> $%d::jsonb", len(args))
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, customer_id, meter_id,
			quantity, properties, COALESCE(idempotency_key,''), timestamp,
			provider_cost_micros, COALESCE(provider_cost_source,'')
		FROM usage_events
		`+where+`
		ORDER BY timestamp DESC, id DESC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var e domain.UsageEvent
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CustomerID, &e.MeterID,
			&e.Quantity, propertiesScanner{&e.Dimensions},
			&e.IdempotencyKey, &e.Timestamp,
			&e.ProviderCostMicros, &e.ProviderCostSource); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return rows.Err()
}
