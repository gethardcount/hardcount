package usage

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	Ingest(ctx context.Context, tenantID string, event domain.UsageEvent) (domain.UsageEvent, error)
	// IngestBatch writes the events in one transaction, all or none. An event
	// already stored under its key is counted in the second result, not an
	// error. The first result is the indexes of the events it wrote.
	IngestBatch(ctx context.Context, tenantID string, events []domain.UsageEvent) ([]int, int, error)
	// IngestCall writes one LiteLLM call's events in one transaction. It
	// returns false, with nothing written, when any of their keys is already
	// stored.
	IngestCall(ctx context.Context, tenantID string, events []domain.UsageEvent) (bool, error)
	// GetByIdempotencyKey returns the event stored under key, or
	// errs.ErrNotFound.
	GetByIdempotencyKey(ctx context.Context, tenantID, key string) (domain.UsageEvent, error)
	List(ctx context.Context, filter ListFilter) ([]domain.UsageEvent, int, error)
	Aggregate(ctx context.Context, filter ListFilter) (Aggregate, error)
	// AggregateForBillingPeriod sums a customer's events of each meter in
	// [from, to). A meter whose sum is zero is left out.
	AggregateForBillingPeriod(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) (map[string]decimal.Decimal, error)

	// AggregateClaims sums a customer's events of one meter in [from, to),
	// one quantity for each claim. A claim is a price and the labels it
	// matches. An event goes to the first claim, in the order given, whose
	// labels it has. Events no claim takes are one more entry, with PriceID
	// "".
	AggregateClaims(ctx context.Context, tenantID, customerID, meterID string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error)

	// AggregateDailyBuckets sums a customer's events in [from, to) for each
	// UTC day and meter. A day without events has no row.
	AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error)
}

// DailyBucketRow is one meter's quantity on one UTC day.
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
	// Dimensions keeps only events that have every one of these labels, with
	// values of the same JSON type.
	Dimensions map[string]any
	Limit      int
	Offset     int
	// DayLoc is the time zone whose days Aggregate's daily series uses. nil
	// means UTC.
	DayLoc *time.Location
}

// Aggregate is the answer to GET /v1/usage-events/aggregate: totals over
// every event that matches the filter.
//
// TotalUnits adds quantities of different meters, whatever their units. It is
// kept for API clients; the dashboard shows ByMeter instead.
type Aggregate struct {
	TotalEvents     int             `json:"total_events"`
	TotalUnits      decimal.Decimal `json:"total_units"`
	ActiveMeters    int             `json:"active_meters"`
	ActiveCustomers int             `json:"active_customers"`
	ByMeter         []MeterTotal    `json:"by_meter"`
}

// MeterTotal is one meter's totals, priced or not. The meters are ordered by
// Total, largest first.
type MeterTotal struct {
	MeterID   string          `json:"meter_id"`
	Total     decimal.Decimal `json:"total"`
	Events    int             `json:"events"`
	Customers int             `json:"customers"`
	// Peak is the highest single reported quantity.
	Peak  decimal.Decimal `json:"peak"`
	Daily []DailyValue    `json:"daily"`
}

// DailyValue is a meter's quantity on one day. A day without events is left
// out.
type DailyValue struct {
	Date  string          `json:"date"` // YYYY-MM-DD in the request's tz
	Value decimal.Decimal `json:"value"`
}
