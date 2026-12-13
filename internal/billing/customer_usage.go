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
// each plan, from billing_intervals) give its windows, which are cut at `to`
// and at its cancel. Each plan's prices are read at its pin of the current
// period: the instant a plan's prices are read at for that period
// (estimateSegments). Past periods are not priced at their own pins
// (ADR-130 §10). A subscription with no current period is priced as if its
// period started at `from`.
//
// The windows are built out to reach (windowReach), past `to`, and cut at
// `to` after the floors moved their starts. Why: an earlier subscription's
// end at or after `to` is a floor too. Built only to `to`, that end falls
// outside the window and is not applied, so a window that ends at an
// earlier subscription's end would rate that subscription's last day on
// both.
func (e *Engine) RateWindow(ctx context.Context, sub domain.Subscription, from, to time.Time) (domain.RatedSubscription, error) {
	plans, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	reach := windowReach(sub, to)
	stretches, pins, err := e.estimateSegments(ctx, sub, from, reach)
	if err != nil {
		return domain.RatedSubscription{}, fmt.Errorf("resolve segments: %w", err)
	}
	if err := e.hydrateSegmentPlans(ctx, sub, cutStretches(stretches, to), plans); err != nil {
		return domain.RatedSubscription{}, err
	}
	src := e.prices()
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	floors, err := e.loadUsageFloors(ctx, sub, from, reach)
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
	buckets, err := r.rateUsageWindows(ctx, rateWindows(cutWindows(meterUsageIntervals(stretches, planMeters, floors), to)))
	if err != nil {
		return domain.RatedSubscription{}, err
	}
	return domain.RatedSubscription{Usage: ratedRows(buckets), MeterIDs: meterSet(planMeters), Plans: plans}, nil
}

// windowReach is where RateWindow builds sub's windows to: the later of `to`
// and the end of sub's current period, but no later than its cancel. An
// earlier subscription ends before sub starts, so before its current period
// ends. The cancel bound keeps an interval left open from counting past it:
// every cancel closes the interval, but nothing in the schema says so.
func windowReach(sub domain.Subscription, to time.Time) time.Time {
	reach := to
	if sub.CurrentBillingPeriodEnd != nil && sub.CurrentBillingPeriodEnd.After(reach) {
		reach = *sub.CurrentBillingPeriodEnd
	}
	if sub.CanceledAt != nil && sub.CanceledAt.Before(reach) {
		reach = *sub.CanceledAt
	}
	return reach
}

// cutStretches is the stretches cut at `to`: those that start at or after it go.
func cutStretches(stretches []planStretch, to time.Time) []planStretch {
	var out []planStretch
	for _, st := range stretches {
		if !st.start.Before(to) {
			continue
		}
		if st.end.After(to) {
			st.end = to
		}
		out = append(out, st)
	}
	return out
}

// cutWindows is the windows cut at `to`: those that start at or after it go.
func cutWindows(windows map[planMeter][]usageInterval, to time.Time) map[planMeter][]usageInterval {
	out := map[planMeter][]usageInterval{}
	for k, ivs := range windows {
		for _, iv := range ivs {
			if !iv.start.Before(to) {
				continue
			}
			if iv.end.After(to) {
				iv.end = to
			}
			out[k] = append(out[k], iv)
		}
	}
	return out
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
