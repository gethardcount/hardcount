package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// This file prices a subscription's usage for the customer usage page, the
// public cost page and the margin report, with the code that prices the
// invoice (rate.go), so they agree with it (ADR-130).

// RateCurrentPeriod prices the usage of sub's current period as an invoice
// built now would. Without a current period, the result is empty.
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

// RateWindow estimates what sub's usage over [from, to) costs. No invoice is
// made from it. All of it is priced at the prices of sub's current period, not
// at those of each past period (ADR-130). Without a current period, one is
// taken to start at from.
//
// A canceled subscription is priced up to its cancel. billing_intervals alone
// does not say when that was: on data from v0.10 an interval can end later.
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

// ratedRows returns the buckets as RatedUsage rows.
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
