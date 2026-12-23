package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The engine learns where a subscription's plan bills usage only from
// billing_intervals (ADR-101), read as one coverage per subscription
// (domain.Coverage). The subscription's plan, its plan_id, bills all of it:
// migration 00312 refused the time not invoiced yet that an earlier release
// gave another plan. A subscription with a plan and no row is a bug in the
// code that writes the rows, and its billing fails.

// CoverageReader reads a subscription's coverage for the engine. It is
// declared here, where it is used, and *subscription.PostgresStore
// implements it.
type CoverageReader interface {
	// Coverage returns the subscription's coverage. ok is false when it has
	// no billing_intervals row at all.
	Coverage(ctx context.Context, tenantID, subscriptionID string) (domain.Coverage, bool, error)
}

// SetCoverageReader sets the engine's billing_intervals reader. It panics on
// nil: billing_intervals is the only record of what to bill, so an engine
// without it cannot bill. MustValidate refuses to boot without it; the panic
// also stops a test that passes a nil reader.
func (e *Engine) SetCoverageReader(r CoverageReader) {
	if r == nil {
		panic("SetCoverageReader: nil coverage reader — billing_intervals is the only record of a subscription's coverage (ADR-101)")
	}
	e.coverageReader = r
}

// coverage reads sub's coverage. Two shapes would bill zero forever, so the
// read fails instead, and the failure is saved for the operator to
// read (ADR-119):
//   - a subscription with a plan and no row at all;
//   - an active subscription whose coverage ended by the start of its
//     current period. Only a cancel ends a coverage, and it cancels the
//     subscription in the same transaction.
//
// Both are writer bugs, with one exception: a cancel at exactly the period
// start ends the coverage there. If sub was read before that cancel, this
// read fails once, and the next one sees the cancel. A coverage that ends inside the
// current period is a cancel that committed after sub was read; the
// caller's compare-and-set, or its next read, sees the cancel. A coverage
// outside a window is a legitimate zero.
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

// periodRead is what rating a subscription's usage over a window needs:
//   - src reads the plan's prices, once per pin;
//   - pin is the plan's pin: the instant its prices are read at;
//   - meters are the meters the plan prices over the window, in id order:
//     those priced at the pin and those a from_now version after it adds
//     (PricesFromPin.Meters);
//   - windows holds one entry per meter, each over the subscription's one
//     window.
type periodRead struct {
	src     *planPrices
	pin     Pin
	meters  []string
	windows []meterWindow
}

// readPeriod reads what rating sub's usage over [start, end) needs, the way
// the period close bills it: the plan's prices are read at its pin of that
// period (PinOf). A figure that must match the close's invoice reads
// through it.
func (e *Engine) readPeriod(ctx context.Context, sub domain.Subscription, start, end time.Time) (periodRead, error) {
	cov, err := e.coverage(ctx, sub)
	if err != nil {
		return periodRead{}, err
	}
	w := WindowOf(sub, cov, start, end)
	return e.readPlanAt(ctx, sub, w, PinOf(sub, start, w))
}

// readEstimate is readPeriod over a window the caller chose, [from, to),
// except that the plan's prices are read at its pin of sub's current
// period, not of the period its usage fell in (ADR-130 §10). An estimate
// over a chosen window reads through it. A subscription with no current
// period is read as if its period started at from.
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

// readPlanAt reads the meters sub's plan prices over w from pin
// (PricesFromPin.Meters), and gives each the window w. Its price cache is
// new, so each rating reads its own prices. A subscription with no plan reads
// nothing.
func (e *Engine) readPlanAt(ctx context.Context, sub domain.Subscription, w UsageWindow, pin Pin) (periodRead, error) {
	rd := periodRead{
		src: &planPrices{pricing: e.pricing, cache: map[planPin]domain.PricesFromPin{}},
		pin: pin,
	}
	if sub.PlanID == "" {
		return rd, nil
	}
	pp, err := rd.src.PlanPrices(ctx, sub.TenantID, sub.PlanID, rd.pin)
	if err != nil {
		return periodRead{}, err
	}
	rd.meters = pp.Meters()
	rd.windows = meterWindows(w, rd.meters)
	return rd, nil
}
