package billing

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// windowUsage reads and keeps one invoice's usage, so each read is made
// once. One read gives every meter's total for a window (meterTotal). A
// meter not priced by one catch-all price has its per-price buckets read
// once per window and set of prices (claimBuckets). The period close and the
// cancel's final invoice bill their usage lines from it.
//
// meters is every meter the invoice bills, read once for the invoice. The
// totals are read with these meters' aggregations, and the rater of the
// close or cancel reads its meters from here too (closeMeters). So every
// read for the invoice uses one aggregation per meter, even if a PATCH
// that changes a meter's aggregation commits meanwhile (allowed until the
// meter's first event, ADR-130 §2).
type windowUsage struct {
	e         *Engine
	sub       domain.Subscription
	meters    map[string]domain.Meter
	meterAggs map[string]string                     // meters → aggregation
	totals    map[string]map[string]decimal.Decimal // window → meter → total
	buckets   map[string][]domain.ClaimedUsage      // meter|window|claims → price buckets
}

func newWindowUsage(e *Engine, sub domain.Subscription, meters map[string]domain.Meter) *windowUsage {
	aggs := make(map[string]string, len(meters))
	for id, m := range meters {
		aggs[id] = m.Aggregation
	}
	return &windowUsage{e: e, sub: sub, meters: meters, meterAggs: aggs,
		totals: map[string]map[string]decimal.Decimal{}, buckets: map[string][]domain.ClaimedUsage{}}
}

func windowKey(iv usageInterval) string {
	return iv.start.UTC().Format(time.RFC3339Nano) + "|" + iv.end.UTC().Format(time.RFC3339Nano)
}

// meterTotal is the meter's usage over iv by its own aggregation. One read
// covers every meter of the invoice for that window.
func (w *windowUsage) meterTotal(ctx context.Context, meterID string, iv usageInterval) (decimal.Decimal, error) {
	k := windowKey(iv)
	t, ok := w.totals[k]
	if !ok {
		var err error
		t, err = w.e.usage.AggregateForBillingPeriodByAgg(ctx, w.sub.TenantID, w.sub.CustomerID, w.meterAggs, iv.start, iv.end)
		if err != nil {
			return decimal.Zero, fmt.Errorf("aggregate usage [%v, %v): %w", iv.start, iv.end, err)
		}
		w.totals[k] = t
	}
	return t[meterID], nil
}

// claimBuckets is the meter's buckets over iv, one per price, under the
// meter's aggregation.
func (w *windowUsage) claimBuckets(ctx context.Context, meterID string, meter domain.Meter, prices []domain.PlanPrice, iv usageInterval) ([]domain.ClaimedUsage, error) {
	claims := domain.ClaimsOf(prices)
	ids := make([]string, 0, len(claims))
	for _, c := range claims {
		ids = append(ids, c.PriceID)
	}
	k := meterID + "|" + windowKey(iv) + "|" + strings.Join(ids, ",")
	if b, ok := w.buckets[k]; ok {
		return b, nil
	}
	b, err := w.e.usage.AggregateClaims(ctx, w.sub.TenantID, w.sub.CustomerID, meterID, meter.Aggregation, claims, iv.start, iv.end)
	if err != nil {
		return nil, fmt.Errorf("aggregate by price for meter %s [%v, %v): %w", meterID, iv.start, iv.end, err)
	}
	w.buckets[k] = b
	return b, nil
}

// closeMeters is a PriceSource that reads plan prices and customer overrides
// through the embedded PriceSource, and answers each meter from meters, read once
// before rating. The period close and the cancel pass windowUsage.meters;
// rateCurrentPeriod passes its own read (readMeters).
type closeMeters struct {
	PriceSource
	meters map[string]domain.Meter
}

// Meter returns meterID from the meters read before rating, or an error
// when it is not there. Every meter rated is priced by a plan whose meters
// were read (meterUsageIntervals), so a missing meter is a bug. It is not
// read now.
func (c closeMeters) Meter(_ context.Context, _, meterID string) (domain.Meter, error) {
	m, ok := c.meters[meterID]
	if !ok {
		return domain.Meter{}, fmt.Errorf("meter %s is not on the plans the close read", meterID)
	}
	return m, nil
}
