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
	return domain.RatedSubscription{Usage: ratedRows(cp.buckets), MeterIDs: cp.meterIDs, Plans: cp.plans}, nil
}

// RateWindow estimates the price of the subscription's usage over
// [from, to); nothing bills from it. Its plan stretches (the times it was on
// each plan, from billing_intervals) give its windows, which end at `to` or
// at its cancel. Each plan's prices are read at its pin of the current
// period: the instant a plan's prices are read at for that period
// (estimateSegments). Past periods are not priced at their own pins
// (ADR-130 §10). A subscription with no current period is priced as if its
// period started at `from`.
func (e *Engine) RateWindow(ctx context.Context, sub domain.Subscription, from, to time.Time) (domain.RatedSubscription, error) {
	plans, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	// The cancel bound keeps an interval left open from counting past it:
	// every cancel closes the interval, but nothing in the schema says so.
	end := to
	if sub.CanceledAt != nil && sub.CanceledAt.Before(end) {
		end = *sub.CanceledAt
	}
	stretches, pins, err := e.estimateSegments(ctx, sub, from, end)
	if err != nil {
		return domain.RatedSubscription{}, fmt.Errorf("resolve segments: %w", err)
	}
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return domain.RatedSubscription{}, err
	}
	src := e.prices()
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	r := rater{
		prices: src,
		reads:  claimReads{usage: e.usage, tenantID: sub.TenantID, customerID: sub.CustomerID},
		site: rateSite{preview: func(w rateWindow, err error) error {
			return fmt.Errorf("rate meter %s [%v, %v): %w", w.meterID, w.iv.start, w.iv.end, err)
		}},
		pins:     pins,
		tenantID: sub.TenantID,
	}
	buckets, err := r.rateUsageWindows(ctx, rateWindows(meterUsageIntervals(stretches, planMeters)))
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	return domain.RatedSubscription{Usage: ratedRows(buckets), MeterIDs: meterSet(planMeters), Plans: plans}, nil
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
