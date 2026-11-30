package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The engine learns which plan a subscription was on, and when, only from
// billing_intervals (ADR-101). Each row is a span of the subscription's time
// on one plan, written with the plan. Every in-arrears base-fee line and
// every usage window the engine bills comes from these rows: the reader clips
// them to a window and merges touching rows on one plan. A base fee billed in
// advance (the day-1 invoice and the close's upcoming-period line) is billed
// on sub.PlanID; the close reads it after the plan change due at the period
// end. A subscription with a plan and no row is a bug in the code that
// writes the rows, and its billing fails.

// IntervalSnapshotter reads a subscription's billing_intervals rows for the
// engine. It is declared here, where it is used, and
// *subscription.PostgresStore implements it.
type IntervalSnapshotter interface {
	// ListPlanIntervals returns every billing_intervals row of the
	// subscription, in start order, not only those that overlap a window.
	// intervalRows needs all of them to tell two cases apart:
	//   - no row overlaps the window: a legitimate zero;
	//   - no row at all: a bug in the code that writes the rows.
	ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error)
	// ListCustomerMeterCoverageEnds returns, per meter, the instants in the
	// open window (from, to) at which the customer's OTHER subscriptions
	// (every one but excludeSubID) stopped covering it: a billing interval
	// of non-zero width on a plan carrying the meter ended. The usage
	// window's floor (usageFloors) is built from them.
	ListCustomerMeterCoverageEnds(ctx context.Context, tenantID, customerID, excludeSubID string, from, to time.Time) ([]domain.MeterCoverageEnd, error)
}

// SetIntervalReader sets the engine's billing_intervals reader. It panics on
// nil: billing_intervals is the only record of what to bill, so an engine
// without it cannot bill. MustValidate refuses to boot without it; the panic
// also stops a test that passes a nil reader.
func (e *Engine) SetIntervalReader(snap IntervalSnapshotter) {
	if snap == nil {
		panic("SetIntervalReader: nil snapshotter — billing_intervals is the only segment source (ADR-101 Phase 4)")
	}
	e.intervalSnap = snap
}

// periodStretches is sub's plan stretches over [windowStart, windowEnd],
// from billing_intervals (planStretches). A plan an earlier Hardcount release
// changed in the middle of the window gives one stretch per plan.
func (e *Engine) periodStretches(ctx context.Context, sub domain.Subscription, windowStart, windowEnd time.Time) ([]planStretch, error) {
	rows, err := e.intervalRows(ctx, sub)
	if err != nil {
		return nil, err
	}
	return planStretches(rows, windowStart, windowEnd), nil
}

// intervalRows reads sub's billing intervals, in start order. A subscription
// with a plan and no row at all would bill zero forever: that is a writer
// bug, and the read fails instead. Rows that don't overlap a window are a
// legitimate zero.
func (e *Engine) intervalRows(ctx context.Context, sub domain.Subscription) ([]domain.PlanInterval, error) {
	rows, err := e.intervalSnap.ListPlanIntervals(ctx, sub.TenantID, sub.ID)
	if err != nil {
		return nil, fmt.Errorf("billing-intervals read: %w", err)
	}
	if len(rows) == 0 && sub.PlanID != "" {
		return nil, fmt.Errorf("billing-intervals: sub %s on plan %s has no interval rows (writer bug — refusing to bill it as zero)", sub.ID, sub.PlanID)
	}
	return rows, nil
}

// estimateSegments returns, from one read of sub's billing intervals:
//   - its stretches over [from, to]: the time in the window it was on each
//     plan (planStretches);
//   - the pins of its current period (pinsOf): the instant each plan's
//     prices are read at.
//
// It serves an estimate over a chosen window: customer usage (RateWindow)
// and an invoice preview over one (previewWindow). An estimate is priced at
// the current period's prices, not at each past period's own (ADR-130 §10).
// A plan of the window that sub was not on in the current period is priced
// at the current period's start (periodPins.of). A subscription with no
// current period is priced as if its period started at from.
func (e *Engine) estimateSegments(ctx context.Context, sub domain.Subscription, from, to time.Time) ([]planStretch, periodPins, error) {
	rows, err := e.intervalRows(ctx, sub)
	if err != nil {
		return nil, periodPins{}, err
	}
	stretches := planStretches(rows, from, to)
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return stretches, pinsOf(sub, stretches, from), nil
	}
	start, end := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
	return stretches, pinsOf(sub, planStretches(rows, start, end), start), nil
}
