package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// ADR-101: every base-fee and usage stretch the engine bills comes from
// billing_intervals, the record of which plan covered which stretch of a
// subscription's time, written with the plan. The reader only intersects
// rows with a window. A subscription with a plan and no interval row is a
// writer bug, and its billing fails.

// IntervalSnapshotter is the engine's consumer-defined seam for the
// interval read. *subscription.PostgresStore satisfies it directly.
type IntervalSnapshotter interface {
	// ListPlanIntervals returns the subscription's whole interval history,
	// in start order and not limited to a window: intervalRows must tell "no
	// rows overlap this window" (a legitimate zero) from "no rows at all" (a
	// writer bug).
	ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error)
	// ListCustomerMeterCoverageEnds returns, per meter, the instants in the
	// open window (from, to) at which the customer's OTHER subscriptions
	// (every one but excludeSubID) stopped covering it: a billing interval
	// of non-zero width on a plan carrying the meter ended. The usage
	// window's floor (usageFloors) is built from them.
	ListCustomerMeterCoverageEnds(ctx context.Context, tenantID, customerID, excludeSubID string, from, to time.Time) ([]domain.MeterCoverageEnd, error)
}

// SetIntervalReader wires the interval read seam. The snapshotter is a
// required collaborator (MustValidate refuses to boot without it);
// panicking here on nil keeps narrow tests honest — an engine that
// bills needs interval data, there is no other reader.
func (e *Engine) SetIntervalReader(snap IntervalSnapshotter) {
	if snap == nil {
		panic("SetIntervalReader: nil snapshotter — billing_intervals is the only segment source (ADR-101 Phase 4)")
	}
	e.intervalSnap = snap
}

// periodStretches is sub's plan stretches over [windowStart, windowEnd],
// from billing_intervals (planStretches). A plan an earlier release changed
// in the middle of the window gives one stretch per plan.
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

// estimateSegments returns, for an estimate over [from, to] (customer usage
// over a chosen window, a preview of one), sub's stretches over the window
// and the pins of sub's current period (pinsOf), from one read of its
// billing intervals. An estimate is priced at today's prices, not at each
// past period's own (ADR-130 §10), so a plan not on sub in the current
// period reads at that period's start. A subscription with no current
// period is pinned as if its period started at from.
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
