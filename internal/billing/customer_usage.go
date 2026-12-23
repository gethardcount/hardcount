package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// RateCurrentPeriod and RateWindow price a subscription's usage for customer
// usage, the public cost dashboard and the margin report. They use the rater
// (rate.go) that prices the invoice, so the customer page prices usage the
// way the invoice does (ADR-130 §10).

// RateCurrentPeriod rates the usage of sub's current period as the period
// close would bill it now (rateCurrentPeriod). The live balance's unbilled
// usage sums the same rating (unbilledUsageCents). A subscription with no
// current period gives an empty result.
func (e *Engine) RateCurrentPeriod(ctx context.Context, sub domain.Subscription) (domain.RatedSubscription, error) {
	cp, err := e.rateCurrentPeriod(ctx, sub)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	if sub.CurrentBillingPeriodStart == nil {
		return domain.RatedSubscription{}, nil
	}
	return domain.RatedSubscription{Usage: ratedRows(cp.buckets), MeterIDs: cp.meterIDs}, nil
}

// RateWindow estimates the price of sub's usage over [from, to); nothing
// bills from it. The plan's prices are read at its pin of the current
// period (readEstimate, ADR-130 §10), not at each past period's own. A
// subscription with no current period is priced as if its period started
// at `from`.
//
// A canceled subscription is rated up to its cancel. Its billing_intervals
// rows alone do not say where that is: a scheduled cancel of v0.10.x ended
// only the open row, and an earlier one can end after canceled_at.
func (e *Engine) RateWindow(ctx context.Context, sub domain.Subscription, from, to time.Time) (domain.RatedSubscription, error) {
	if sub.CanceledAt != nil && sub.CanceledAt.Before(to) {
		to = *sub.CanceledAt
	}
	rd, err := e.readEstimate(ctx, sub, from, to)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	r := rater{
		prices: rd.src,
		usage:  e.usage, customerID: sub.CustomerID,
		site: rateSite{estimate: func(w meterWindow, err error) error {
			return fmt.Errorf("rate meter %s [%v, %v): %w", w.meterID, w.iv.start, w.iv.end, err)
		}},
		pin:      rd.pin,
		tenantID: sub.TenantID,
	}
	buckets, err := r.rateUsageWindows(ctx, rd.windows)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	return domain.RatedSubscription{Usage: ratedRows(buckets), MeterIDs: rd.meters}, nil
}

// ratedRows is each bucket as a RatedUsage row.
func ratedRows(buckets []ratedBucket) []domain.RatedUsage {
	out := make([]domain.RatedUsage, 0, len(buckets))
	for _, b := range buckets {
		row := domain.RatedUsage{
			PlanID:    b.w.planID,
			MeterID:   b.w.meterID,
			Quantity:  b.agg.Quantity,
			BelowZero: b.agg.Quantity.IsNegative(),
		}
		if b.priced {
			row.PriceID = b.price.ID
			row.DimensionMatch = lineMatch(b.price)
			row.AmountCents = b.amount
			row.UnitAmountDecimal = b.price.UnitAmountCents
		}
		out = append(out, row)
	}
	return out
}
