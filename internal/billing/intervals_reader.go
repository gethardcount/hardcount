package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// This file reads the time a subscription's plan bills usage, its coverage,
// from billing_intervals (ADR-101). Its one plan, plan_id, bills all of it. A
// subscription with a plan and no interval is a bug in the code that writes
// them, and billing it fails.
//
// It also reads the prices of that plan and the meters they name
// (readPlanAt).

// CoverageReader reads a subscription's coverage. *subscription.PostgresStore
// implements it.
type CoverageReader interface {
	// Coverage returns the coverage. The bool is false when there is no
	// billing_intervals row.
	Coverage(ctx context.Context, tenantID, subscriptionID string) (domain.Coverage, bool, error)
}

// SetCoverageReader sets where coverage is read from. It panics on nil,
// because without it nothing can be billed.
func (e *Engine) SetCoverageReader(r CoverageReader) {
	if r == nil {
		panic("SetCoverageReader: nil coverage reader — billing_intervals is the only record of a subscription's coverage (ADR-101)")
	}
	e.coverageReader = r
}

// coverage reads sub's coverage. Two cases are bugs that would bill nothing
// forever, so they are errors, and the failure is saved for the operator
// (ADR-119):
//
//   - a subscription with a plan and no interval;
//   - an active subscription whose coverage ended by the start of its current
//     period. Only a cancel ends it, and that makes the subscription canceled.
//
// A cancel exactly at the period's start can cause the second once, when sub
// was read just before it. The next read sees the cancel.
//
// A coverage that ends inside the period means a cancel was saved after sub
// was read, which the caller notices when it writes.
func (e *Engine) coverage(ctx context.Context, sub domain.Subscription) (domain.Coverage, error) {
	cov, ok, err := e.coverageReader.Coverage(ctx, sub.TenantID, sub.ID)
	if err != nil {
		return domain.Coverage{}, fmt.Errorf("billing-intervals read: %w", err)
	}
	if !ok && sub.PlanID != "" {
		return domain.Coverage{}, fmt.Errorf("billing-intervals: sub %s on plan %s has no interval rows (writer bug — refusing to bill it as zero)", sub.ID, sub.PlanID)
	}
	if ok && sub.Status == domain.SubscriptionActive && cov.End != nil &&
		sub.CurrentBillingPeriodStart != nil && !cov.End.After(*sub.CurrentBillingPeriodStart) {
		return domain.Coverage{}, fmt.Errorf("billing-intervals: active sub %s's coverage ended at %s, by the start of its period at %s (writer bug — refusing to bill it as zero)",
			sub.ID, cov.End.UTC().Format(time.RFC3339), sub.CurrentBillingPeriodStart.UTC().Format(time.RFC3339))
	}
	return cov, nil
}

// periodRead is what it takes to price a subscription's usage over some time:
//
//   - prices are the plan's prices, read at the pin of the billing period
//     (PinOf);
//   - windows has one entry for each meter they price, in order of ID, all
//     over the same time. It is empty when the plan bills none of the time.
type periodRead struct {
	prices  domain.PricesFromPin
	windows []meterWindow
}

// readPeriod reads what it takes to price sub's usage over [start, end) as the
// invoice of that period does. Use it for every figure that must match the
// invoice.
func (e *Engine) readPeriod(ctx context.Context, sub domain.Subscription, start, end time.Time) (periodRead, error) {
	cov, err := e.coverage(ctx, sub)
	if err != nil {
		return periodRead{}, err
	}
	w := WindowOf(sub, cov, start, end)
	return e.readPlanAt(ctx, sub, w, PinOf(sub, start, w))
}

// readEstimate is readPeriod for any time the caller chooses, [from, to), at
// the prices of sub's current period (ADR-130). Use it for estimates. Without
// a current period, one is taken to start at from.
func (e *Engine) readEstimate(ctx context.Context, sub domain.Subscription, from, to time.Time) (periodRead, error) {
	cov, err := e.coverage(ctx, sub)
	if err != nil {
		return periodRead{}, err
	}
	w := WindowOf(sub, cov, from, to)
	pin := PinOf(sub, from, w)
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodEnd != nil {
		start := *sub.CurrentBillingPeriodStart
		pin = PinOf(sub, start, WindowOf(sub, cov, start, *sub.CurrentBillingPeriodEnd))
	}
	return e.readPlanAt(ctx, sub, w, pin)
}

// readPlanAt reads the prices of sub's plan at pin and each meter they price,
// and gives each meter the window w. Without a plan it reads nothing, and with
// an empty window no meter.
//
// The prices are read once, here, so all of the usage is priced at the same
// ones. A price or a meter that cannot be read is an error, so no bill is made
// without its usage. The meters are read in order of ID, so the error names
// the same meter each time.
func (e *Engine) readPlanAt(ctx context.Context, sub domain.Subscription, w UsageWindow, pin Pin) (periodRead, error) {
	if sub.PlanID == "" {
		return periodRead{}, nil
	}
	prices, err := e.pricing.PlanPricesFrom(ctx, sub.TenantID, sub.PlanID, pin.At, pin.Until)
	if err != nil {
		return periodRead{}, fmt.Errorf("prices of plan %s at %s: %w", sub.PlanID, pin.At.Format(time.RFC3339), err)
	}
	rd := periodRead{prices: prices}
	if w.empty() {
		return rd, nil
	}
	for _, meterID := range prices.Meters() {
		meter, err := e.pricing.GetMeter(ctx, sub.TenantID, meterID)
		if err != nil {
			return periodRead{}, fmt.Errorf("get meter %s: %w", meterID, err)
		}
		rd.windows = append(rd.windows, meterWindow{planID: w.PlanID, meter: meter, iv: usageInterval{start: w.From, end: w.To}})
	}
	return rd, nil
}
