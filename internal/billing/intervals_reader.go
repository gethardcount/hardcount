package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The engine learns which plan a subscription was on, and when, only from
// billing_intervals (ADR-101). Each row is a span of the subscription's time
// on one plan, written with the plan. Every usage window the engine bills
// comes from these rows: the reader clips them to a window and merges
// touching rows on one plan. A subscription with a plan and no row is a bug
// in the code that writes the rows, and its billing fails.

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

// periodRead is what rating a subscription's usage over a window needs:
//   - src reads each plan's prices, once per pin;
//   - pins holds each plan's pin: the instant its prices are read at;
//   - planMeters holds the meters each plan prices at its pin;
//   - windows holds, per (plan, meter), the spans its usage is rated over
//     (meterUsageIntervals).
type periodRead struct {
	src        *planPrices
	pins       periodPins
	planMeters map[string][]string
	windows    map[planMeter][]usageInterval
}

// readPeriod reads what rating sub's usage over [start, end] needs, the way
// the period close bills it (PeriodPlans): each plan's prices are read at
// its pin of that period. A figure that must match the close's invoice
// reads through it.
//
// plans must hold sub's plan. readPeriod adds to it every plan only a
// stretch names: a plan an earlier release changed away from in the middle
// of the period.
func (e *Engine) readPeriod(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, start, end time.Time) (periodRead, error) {
	rows, err := e.intervalRows(ctx, sub)
	if err != nil {
		return periodRead{}, err
	}
	p := PeriodPlans(sub, start, end, rows)
	return e.readPlansAt(ctx, sub, plans, p.stretches, p.pins)
}

// readEstimate is readPeriod over a window the caller chose, [from, to],
// except that each plan's prices are read at its pin of sub's current
// period, not of the period its usage fell in (ADR-130 §10). An estimate
// over a chosen window reads through it.
//   - A plan sub was not on in the current period is read at the current
//     period's start (periodPins.of).
//   - A subscription with no current period is read as if its period
//     started at from.
func (e *Engine) readEstimate(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, from, to time.Time) (periodRead, error) {
	rows, err := e.intervalRows(ctx, sub)
	if err != nil {
		return periodRead{}, err
	}
	window := PeriodPlans(sub, from, to, rows)
	pins := window.pins
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodEnd != nil {
		pins = PeriodPlans(sub, *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd, rows).pins
	}
	return e.readPlansAt(ctx, sub, plans, window.stretches, pins)
}

// readPlansAt reads into plans every plan only a stretch names, then the
// meters each plan prices at its pin in pins, and builds the windows from
// the stretches. Its price cache is new, so each rating reads its own
// prices.
func (e *Engine) readPlansAt(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, stretches []planStretch, pins periodPins) (periodRead, error) {
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return periodRead{}, err
	}
	src := &planPrices{pricing: e.pricing, cache: map[planPin]domain.PricesFromPin{}}
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return periodRead{}, err
	}
	return periodRead{src: src, pins: pins, planMeters: planMeters, windows: meterUsageIntervals(stretches, planMeters)}, nil
}
