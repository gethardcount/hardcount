package usage

import (
	"context"
	"database/sql"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	Ingest(ctx context.Context, tenantID string, event domain.UsageEvent) (domain.UsageEvent, error)
	// IngestAudited runs emit, when not nil, on the ingest's own transaction
	// after the insert, only when the row was written; an emit error rolls
	// the write back. A BACKFILL writes its audit row there (ADR-090; see
	// PostgresStore.IngestAudited).
	IngestAudited(ctx context.Context, tenantID string, event domain.UsageEvent, emit func(tx *sql.Tx, out domain.UsageEvent) error) (domain.UsageEvent, error)
	// IngestBatch writes every event in ONE transaction — all-or-nothing,
	// so a client retry after a mid-batch abort never re-ingests a
	// committed prefix. Idempotency replays are counted in deduped, not
	// errors. Returns the indices of the events it inserted, the number
	// deduplicated, and the error.
	IngestBatch(ctx context.Context, tenantID string, events []domain.UsageEvent) ([]int, int, error)
	// IngestCall writes one LiteLLM call's rows in one transaction. It
	// reports false, with nothing written, when any of their keys is already
	// stored.
	IngestCall(ctx context.Context, tenantID string, events []domain.UsageEvent) (bool, error)
	// GetByIdempotencyKey returns the event a replayed key originally
	// wrote (errs.ErrNotFound when absent). Backs replay-as-success on
	// the public ingest door.
	GetByIdempotencyKey(ctx context.Context, tenantID, key string) (domain.UsageEvent, error)
	List(ctx context.Context, filter ListFilter) ([]domain.UsageEvent, int, error)
	Aggregate(ctx context.Context, filter ListFilter) (Aggregate, error)
	// AggregateForBillingPeriod sums a customer's events of each meter in
	// [from, to). A meter whose sum is zero is absent.
	AggregateForBillingPeriod(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) (map[string]decimal.Decimal, error)

	// AggregateClaims sums a customer's events of one meter in [from, to)
	// into one quantity per claim. Each event belongs to the first claim, in
	// the order given, whose match its dimensions contain; an event no claim
	// takes is returned as the unclaimed entry (PriceID "").
	AggregateClaims(ctx context.Context, tenantID, customerID, meterID string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error)

	// AggregateDailyBuckets returns events bucketed to UTC-day granularity
	// over [from, to) for the given customer × meter set. One row per
	// (bucket_start, meter_id) — the service fills missing buckets with
	// zero so chart consumers get continuous time. Sums to the same
	// per-meter total as AggregateForBillingPeriod over the same window;
	// powers the daily-bar-chart on the customer-usage view (matches
	// Datadog / OpenAI / AWS Cost Explorer's primary visual primitive).
	AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error)
}

// DailyBucketRow is one (bucket_start, meter) cell from the bucket
// aggregation. Storage-shape only; the service composes these into
// the gap-filled DailyBucket presentation type before serving.
type DailyBucketRow struct {
	BucketStart time.Time
	MeterID     string
	Quantity    decimal.Decimal
}

type ListFilter struct {
	TenantID   string
	CustomerID string
	MeterID    string
	From       *time.Time
	To         *time.Time
	// Dimensions filters events whose properties JSONB CONTAINS every
	// pair (`properties @> $1` — multi-key containment is AND; served by
	// the GIN index from migration 0062). Values are typed: the handler
	// parses "cached=true" / "attempt=2" as JSON literals and everything
	// else as strings, matching how ingest stored them. Pre-2026-07-05
	// the dashboard SENT this param and the server silently dropped it —
	// unfiltered data rendered as filtered.
	Dimensions map[string]any
	Limit      int
	Offset     int
	// DayLoc is read by Aggregate only: the per-meter daily series buckets
	// events by calendar day in this location. nil means UTC.
	DayLoc *time.Location
}

// Aggregate is the response shape of GET /v1/usage-events/aggregate. It
// powers the stat cards + "Usage by Meter" breakdown on the dashboard's
// /usage page so they reflect server-side filtered totals rather than
// reductions over the current page of events.
//
// TotalUnits is decimal-string-encoded (NUMERIC(38,12) per ADR-005) so
// fractional GPU-hours and partial tokens round-trip without loss. It adds
// quantities across meters, whatever their units, so it is kept
// for API compatibility only; the dashboard shows ByMeter[].Total instead.
type Aggregate struct {
	TotalEvents     int             `json:"total_events"`
	TotalUnits      decimal.Decimal `json:"total_units"`
	ActiveMeters    int             `json:"active_meters"`
	ActiveCustomers int             `json:"active_customers"`
	ByMeter         []MeterTotal    `json:"by_meter"`
}

// MeterTotal is the per-meter row in Aggregate.ByMeter — one entry per
// distinct meter_id matching the filter, sorted by Total DESC.
//
// Total is the sum of the matching events' quantities, priced or not.
type MeterTotal struct {
	MeterID   string          `json:"meter_id"`
	Total     decimal.Decimal `json:"total"`
	Events    int             `json:"events"`
	Customers int             `json:"customers"`
	// Peak is the highest single reported quantity.
	Peak  decimal.Decimal `json:"peak"`
	Daily []DailyValue    `json:"daily"`
}

// DailyValue is the sum of a meter's quantities on one calendar day. Days
// without events are absent.
type DailyValue struct {
	Date  string          `json:"date"` // YYYY-MM-DD in the request's tz
	Value decimal.Decimal `json:"value"`
}
