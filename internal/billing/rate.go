package billing

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// rateUsageWindows prices a subscription period's usage for every caller
// (ADR-130):
//   - the period close (buildLineItems) and the immediate cancel
//     (buildCancelLineItems);
//   - the previews (previewWindow, previewAsClose);
//   - the live credit balance (unbilledUsageCents);
//   - customer usage (RateCurrentPeriod, RateWindow).
//
// Each caller chooses the windows and words what was left out. The period
// close and the cancel log it and count it; a preview shows a warning.
//
// A window (UsageWindow) is the span of a period a plan bills a meter over.
// Each window is priced by its own plan's prices (ADR-130 §9). So a period
// that an earlier Hardcount release's plan change split between two plans
// pricing one meter bills two lines.

// PriceSource reads the meters and plan prices that rateUsageWindows prices
// usage with. It is declared here, where it is used. planPrices implements
// it over the pricing store.
type PriceSource interface {
	// Meter is the meter whose usage is priced.
	Meter(ctx context.Context, tenantID, meterID string) (domain.Meter, error)
	// PlanPrices returns the plan's prices over the period from its pin
	// (domain.PricesFromPin): those in force at pin.at (the instant the
	// plan's prices are read at for the period), in claim order, and each
	// from_now version after it and before pin.until (ADR-130 §4).
	PlanPrices(ctx context.Context, tenantID, planID string, pin ratePin) (domain.PricesFromPin, error)
}

// ratePin is a plan's pin: the instant a plan's prices are read at for one
// billing period of a subscription. periodPins says how it is chosen. Every
// window of the plan in the period, and every caller that prices the period,
// reads the plan's prices at this one instant, so they all agree (ADR-130 §4
// step 3, as amended 2026-10-26 and 2026-11-30).
//
// until is the end of the subscription's last stretch on the plan in the
// period. A from_now version written between at and until splits the
// windows of its meter (ADR-130 §4, amendment 2026-12-08); one written
// later is in no window of the period. At or before at, only the pin's
// prices are read.
type ratePin struct {
	at, until time.Time
}

// periodPins holds the pin of each plan of one billing period of a
// subscription: the instant that plan's prices are read at for the period.
// A plan's pin is the later of the period start and the first instant in
// the period the subscription was on the plan. So:
//   - A plan the subscription was on before the period is read at the period
//     start. A price change made after that applies from the next period.
//   - A plan joined in the period is read where it was joined: at a new
//     subscription's start, or, after a plan change by an earlier Hardcount
//     release, at the start of the planStretch (the time in a period the
//     subscription was on one plan) on the new plan.
//   - A plan left and joined again in the period keeps its first pin, so a
//     period is never repriced.
type periodPins struct {
	// start is the period start. It is the pin of any plan the subscription
	// was not on in the period.
	start  ratePin
	byPlan map[string]ratePin
}

// of returns planID's pin (the instant its prices are read at): its own
// entry, or the period start for a plan the subscription was not on in the
// period.
func (p periodPins) of(planID string) ratePin {
	if pin, ok := p.byPlan[planID]; ok {
		return pin
	}
	return p.start
}

// planStretch is a stretch: the time [start, end) in a billing period (or in
// the window an estimate prices) the subscription was on one plan, planID.
// It is one billing_intervals row clipped to the period, with touching rows
// on the same plan merged into one. ADR-130's word table calls it a window.
type planStretch struct {
	planID     string
	start, end time.Time
}

// planStretches returns the stretches of [start, end] (the times the
// subscription was on one plan) from its billing intervals (rows, in start
// order):
//   - each row is clipped to [start, end];
//   - a row left empty is dropped;
//   - touching rows on the same plan merge, so a split that changes nothing
//     never bills as two lines.
//
// The whole-day rules were applied when the rows were written (ADR-101), so
// it only clips and merges. Rows of one subscription never overlap
// (billing_intervals_no_overlap), so the stretches come in time order.
func planStretches(rows []domain.PlanInterval, start, end time.Time) []planStretch {
	var out []planStretch
	for _, iv := range rows {
		s := iv.StartsAt
		if s.Before(start) {
			s = start
		}
		e := end
		if iv.EndsAt != nil && iv.EndsAt.Before(end) {
			e = *iv.EndsAt
		}
		if !e.After(s) {
			continue
		}
		if n := len(out); n > 0 && out[n-1].planID == iv.PlanID && out[n-1].end.Equal(s) {
			out[n-1].end = e
			continue
		}
		out = append(out, planStretch{planID: iv.PlanID, start: s, end: e})
	}
	return out
}

// pinsOf returns the pins of sub's period that starts at periodStart: the
// instant each plan's prices are read at for the period. It works from the
// period's stretches (planStretches), the times the subscription was on each
// plan. A plan's pin is the latest of:
//   - the start of its first stretch;
//   - the subscription's start (a new subscription's first period starts at
//     midnight of its first day, before the subscription started);
//   - periodStart.
//
// Every caller that prices a period takes its pins from here: the period
// close, the cancel, the previews, the live balance, customer usage, and
// usage ingest (PeriodPlans).
func pinsOf(sub domain.Subscription, stretches []planStretch, periodStart time.Time) periodPins {
	out := periodPins{start: ratePin{at: periodStart.UTC()}, byPlan: map[string]ratePin{}}
	for _, st := range stretches {
		at := st.start
		// Move the pin to the subscription's start when that is later. A
		// subscription canceled before it started (a draft from an earlier
		// release, or one migration 00235 canceled) has no StartedAt, so its
		// pin stays at the stretch start.
		if sub.StartedAt != nil && sub.StartedAt.After(at) {
			at = *sub.StartedAt
		}
		if at.Before(periodStart) {
			at = periodStart
		}
		cur, ok := out.byPlan[st.planID]
		if !ok || at.Before(cur.at) {
			cur.at = at.UTC()
		}
		if st.end.After(cur.until) {
			cur.until = st.end.UTC()
		}
		out.byPlan[st.planID] = cur
	}
	return out
}

// PlanStretch is one stretch [From, To) of a billing period during which a
// subscription was on PlanID.
type PlanStretch struct {
	PlanID   string
	From, To time.Time
}

// UsageWindow is a window: the span [From, To) of a billing period over
// which the period close bills one meter's usage by PlanID's prices. It is
// the time the subscription was on PlanID (a stretch), for a meter PlanID
// prices. It starts at the stretch's start, or at the latest instant strictly
// inside the stretch at which another subscription of the customer stopped
// billing the meter (usageFloors.start).
type UsageWindow struct {
	PlanID   string
	From, To time.Time
}

// PeriodPlan tells usage ingest how the period close bills one billing
// period's usage:
//   - its stretches (planStretches): the time in the period the subscription
//     was on each plan;
//   - each plan's pin (pinsOf): the instant its prices are read at;
//   - once the plans' meters are read at those pins, its usage windows
//     (UsageWindows).
type PeriodPlan struct {
	stretches []planStretch
	// Pins holds, by plan id, the plan's pin for the period.
	Pins map[string]Pin
	// BilledFrom is the start of the subscription's earliest billing
	// interval: where the close began to bill it, the start of its first
	// period (ADR-101).
	BilledFrom *time.Time
}

// PeriodPlans reads sub's billing period [start, end) the way the period
// close bills it, from its billing intervals (rows, in start order):
//   - each stretch of the period the subscription was on one plan;
//   - each plan's pin: the instant its prices are read at for the period;
//   - where the period close began to bill the subscription (BilledFrom).
func PeriodPlans(sub domain.Subscription, start, end time.Time, rows []domain.PlanInterval) PeriodPlan {
	var billedFrom *time.Time
	if len(rows) > 0 {
		at := rows[0].StartsAt
		billedFrom = &at
	}
	stretches := planStretches(rows, start, end)
	pins := pinsOf(sub, stretches, start)
	byPlan := make(map[string]Pin, len(pins.byPlan))
	for planID, pin := range pins.byPlan {
		byPlan[planID] = Pin{At: pin.at, Until: pin.until}
	}
	return PeriodPlan{stretches: stretches, Pins: byPlan, BilledFrom: billedFrom}
}

// Pin is a plan's pin for a period: At, the instant its prices are read at,
// and Until, the end of its last stretch in the period. A from_now version
// from Until on is in no stretch of the plan (ratePin).
type Pin struct {
	At, Until time.Time
}

// Stretches is the period's plan stretches.
func (p PeriodPlan) Stretches() []PlanStretch {
	out := make([]PlanStretch, 0, len(p.stretches))
	for _, st := range p.stretches {
		out = append(out, PlanStretch{PlanID: st.planID, From: st.start, To: st.end})
	}
	return out
}

// UsageWindows returns, by meter, the windows over which the period close
// bills the meter's usage, each with the plan that bills it
// (meterUsageIntervals). A window starts at its stretch's start, or at the
// latest instant strictly inside the stretch at which another subscription
// of the customer stopped billing the meter (usageFloors.start).
//   - planMeters is the meters each plan prices at its pin, the instant its
//     prices are read at for the period.
//   - coverageEnds is what the period close reads for the period: the
//     instants the customer's other subscriptions stopped billing each meter
//     (CoverageEnds over [start, end], with the meters each ended plan priced
//     at its pin).
func (p PeriodPlan) UsageWindows(planMeters map[string][]string, coverageEnds []domain.MeterCoverageEnd) map[string][]UsageWindow {
	windows := meterUsageIntervals(p.stretches, planMeters, floorsOf(coverageEnds))
	out := map[string][]UsageWindow{}
	for _, k := range slices.SortedFunc(maps.Keys(windows), func(a, b planMeter) int {
		return cmp.Or(cmp.Compare(a.meterID, b.meterID), cmp.Compare(a.planID, b.planID))
	}) {
		for _, iv := range windows[k] {
			out[k.meterID] = append(out[k.meterID], UsageWindow{PlanID: k.planID, From: iv.start, To: iv.end})
		}
	}
	return out
}

// planPrices is the PriceSource over the pricing store. It reads each plan's
// prices from a pin (the instant a plan's prices are read at for the period)
// once, and caches them for one rating: one pricing of a subscription's
// usage. So every window and part of the plan, and planMetersAt, which
// builds the windows' meters, see one snapshot.
type planPrices struct {
	pricing PricingReader
	cache   map[planPin]domain.PricesFromPin
}

type planPin struct {
	planID string
	pin    ratePin
}

// prices returns a planPrices with an empty cache. Each pricing of a
// subscription's usage takes a new one, so it reads its own prices.
func (e *Engine) prices() *planPrices {
	return &planPrices{pricing: e.pricing, cache: map[planPin]domain.PricesFromPin{}}
}

func (p *planPrices) Meter(ctx context.Context, tenantID, meterID string) (domain.Meter, error) {
	return p.pricing.GetMeter(ctx, tenantID, meterID)
}

func (p *planPrices) PlanPrices(ctx context.Context, tenantID, planID string, pin ratePin) (domain.PricesFromPin, error) {
	k := planPin{planID: planID, pin: pin}
	if got, ok := p.cache[k]; ok {
		return got, nil
	}
	got, err := p.pricing.PlanPricesFrom(ctx, tenantID, planID, pin.at, pin.until)
	if err != nil {
		return domain.PricesFromPin{}, fmt.Errorf("prices of plan %s at %s: %w", planID, pin.at.Format(time.RFC3339), err)
	}
	p.cache[k] = got
	return got, nil
}

// planMetersAt returns, for each plan, the meters it prices in the period
// (ADR-130 §4 step 4): those with a price in force at its pin in pins (the
// instant the plan's prices are read at for the period), and those a
// from_now version adds a price to before the subscription left the plan.
// A meter whose prices were all removed before the pin is not on the plan
// for that period, and neither is a meter whose first price comes later
// for the next period.
func planMetersAt(ctx context.Context, src PriceSource, tenantID string, plans map[string]domain.Plan, pins periodPins) (map[string][]string, error) {
	out := make(map[string][]string, len(plans))
	for _, planID := range slices.Sorted(maps.Keys(plans)) {
		pp, err := src.PlanPrices(ctx, tenantID, planID, pins.of(planID))
		if err != nil {
			return nil, err
		}
		if meters := pp.Meters(); len(meters) > 0 {
			out[planID] = meters
		}
	}
	return out, nil
}

// meterSet is the meters of planMeters, each once, in id order.
func meterSet(planMeters map[string][]string) []string {
	seen := map[string]bool{}
	for _, meters := range planMeters {
		for _, m := range meters {
			seen[m] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// readMeters reads every meter of planMeters once. An unreadable meter is an
// error (retried per ADR-119).
func (e *Engine) readMeters(ctx context.Context, tenantID string, planMeters map[string][]string) (map[string]domain.Meter, error) {
	meters := map[string]domain.Meter{}
	for _, planID := range slices.Sorted(maps.Keys(planMeters)) {
		for _, meterID := range planMeters[planID] {
			if _, ok := meters[meterID]; ok {
				continue
			}
			m, err := e.pricing.GetMeter(ctx, tenantID, meterID)
			if err != nil {
				return nil, fmt.Errorf("get meter %s: %w", meterID, err)
			}
			meters[meterID] = m
		}
	}
	return meters, nil
}

// rateWindow is one window (UsageWindow) over which one plan's prices for
// one meter price its usage, after touching windows of the same plan and
// meter are merged (rateWindows).
type rateWindow struct {
	planID  string
	meterID string
	iv      usageInterval
}

// usageReads reads one meter's usage as buckets: the usage each price of the
// meter takes, and the usage no price takes (PriceID "").
type usageReads interface {
	// windowBuckets reads a whole window.
	windowBuckets(ctx context.Context, w rateWindow, prices []domain.PlanPrice) ([]domain.ClaimedUsage, error)
	// partBuckets reads one part of a window (rater.readParts) per price,
	// never in the read that covers every meter: that read would read every
	// meter's events again for each part.
	partBuckets(ctx context.Context, meterID string, prices []domain.PlanPrice, iv usageInterval) ([]domain.ClaimedUsage, error)
}

// catchAllOnly reports whether prices is one price that takes every event
// of its meter: its bucket is the meter's whole usage.
func catchAllOnly(prices []domain.PlanPrice) bool {
	return len(prices) == 1 && len(prices[0].DimensionMatch) == 0
}

// windowBuckets reads one meter's usage over a window for the period close
// and the cancel:
//   - a meter priced by one catch-all price is read in the one read that
//     covers every meter of the invoice for the window
//     (AggregateForBillingPeriod); its total is that price's bucket;
//   - any other meter is read per price (AggregateClaims).
func (w *windowUsage) windowBuckets(ctx context.Context, rw rateWindow, prices []domain.PlanPrice) ([]domain.ClaimedUsage, error) {
	if catchAllOnly(prices) {
		total, err := w.meterTotal(ctx, rw.meterID, rw.iv)
		if err != nil {
			return nil, err
		}
		return []domain.ClaimedUsage{{PriceID: prices[0].ID, Quantity: total}}, nil
	}
	return w.claimBuckets(ctx, rw.meterID, prices, rw.iv)
}

func (w *windowUsage) partBuckets(ctx context.Context, meterID string, prices []domain.PlanPrice, iv usageInterval) ([]domain.ClaimedUsage, error) {
	return w.claimBuckets(ctx, meterID, prices, iv)
}

// claimReads is how the previews, the live balance and customer usage read
// a window: every meter through AggregateClaims.
type claimReads struct {
	usage                UsageAggregator
	tenantID, customerID string
}

func (r claimReads) windowBuckets(ctx context.Context, w rateWindow, prices []domain.PlanPrice) ([]domain.ClaimedUsage, error) {
	return r.partBuckets(ctx, w.meterID, prices, w.iv)
}

func (r claimReads) partBuckets(ctx context.Context, meterID string, prices []domain.PlanPrice, iv usageInterval) ([]domain.ClaimedUsage, error) {
	aggs, err := r.usage.AggregateClaims(ctx, r.tenantID, r.customerID, meterID, domain.ClaimsOf(prices), iv.start, iv.end)
	if err != nil {
		return nil, fmt.Errorf("aggregate by price: %w", err)
	}
	return aggs, nil
}

// rateSite is who rates, for the wording of a failure: the period close
// (the zero value), the cancel ("… on cancel"), or a preview, which names
// its window.
type rateSite struct {
	cancel  bool
	preview func(w rateWindow, err error) error
}

// fail returns err as a failure inside window w is reported: wrapped by
// s.preview when it is set, unchanged otherwise.
func (s rateSite) fail(w rateWindow, err error) error {
	if s.preview != nil {
		return s.preview(w, err)
	}
	return err
}

// on is the cancel's suffix on a failure that names the meter.
func (s rateSite) on() string {
	if s.cancel {
		return " on cancel"
	}
	return ""
}

// rater prices one subscription's usage windows. Each window is priced at
// its plan's pin in pins: the instant the plan's prices are read at for the
// period.
type rater struct {
	prices   PriceSource
	reads    usageReads
	site     rateSite
	pins     periodPins
	tenantID string
}

// ratedBucket is one usage bucket of one window: the usage one version of a
// price of the meter took, or the usage no price took. Its w is the window
// with iv narrowed to the parts the version was in force. It is priced, or
// left out because:
//   - no price of the window's plan takes it (unpriced); or
//   - it is below zero after corrections (negative usage events, which
//     ingest accepts to correct earlier usage).
type ratedBucket struct {
	w      rateWindow
	meter  domain.Meter
	agg    domain.ClaimedUsage
	priced bool
	price  domain.PlanPrice // the version that prices it
	amount int64
}

// rateUsageWindows prices each window's usage buckets in order, each part
// of a window at the versions in force at its start (readParts, rateParts).
//
// It returns the buckets in order. On a failure it also returns the buckets
// before the failure, so the period close and the cancel log what they left
// out up to there.
func (r rater) rateUsageWindows(ctx context.Context, windows []rateWindow) ([]ratedBucket, error) {
	var out []ratedBucket
	meters := map[string]domain.Meter{}
	for _, w := range windows {
		meter, ok := meters[w.meterID]
		if !ok {
			var err error
			if meter, err = r.prices.Meter(ctx, r.tenantID, w.meterID); err != nil {
				if r.site.preview != nil {
					return out, r.site.fail(w, fmt.Errorf("get meter: %w", err))
				}
				return out, fmt.Errorf("get meter %s%s: %w", w.meterID, r.site.on(), err)
			}
			meters[w.meterID] = meter
		}
		pp, err := r.prices.PlanPrices(ctx, r.tenantID, w.planID, r.pins.of(w.planID))
		if err != nil {
			return out, r.site.fail(w, err)
		}
		parts, err := r.readParts(ctx, w, pp)
		if err != nil {
			if r.site.cancel {
				err = fmt.Errorf("cancel: %w", err)
			}
			return out, r.site.fail(w, err)
		}
		buckets, err := r.rateParts(w, meter, parts)
		out = append(out, buckets...)
		if err != nil {
			return out, r.site.fail(w, err)
		}
	}
	return out, nil
}

// part is a span of a window priced by one set of versions: the prices of
// the window's meter in force at its start (PricesFromPin.PricesAt), and the
// usage each took.
type part struct {
	iv     usageInterval
	prices []domain.PlanPrice
	aggs   []domain.ClaimedUsage
}

// readParts splits window w at the from_now versions of its meter's prices
// (PricesFromPin.PartStarts) and reads each part's buckets. A part in which
// the plan has no price on the meter is not read: the plan does not bill
// the meter then. A window with no from_now version inside it is one part,
// read whole (windowBuckets), so its reads do not change.
func (r rater) readParts(ctx context.Context, w rateWindow, pp domain.PricesFromPin) ([]part, error) {
	starts := append([]time.Time{w.iv.start}, pp.PartStarts(w.meterID, w.iv.start, w.iv.end)...)
	var out []part
	for i, at := range starts {
		iv := usageInterval{start: at, end: w.iv.end}
		if i+1 < len(starts) {
			iv.end = starts[i+1]
		}
		prices := pp.PricesAt(w.meterID, at)
		if len(prices) == 0 {
			continue
		}
		var aggs []domain.ClaimedUsage
		var err error
		if iv == w.iv {
			aggs, err = r.reads.windowBuckets(ctx, w, prices)
		} else {
			aggs, err = r.reads.partBuckets(ctx, w.meterID, prices, iv)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, part{iv: iv, prices: prices, aggs: aggs})
	}
	return out, nil
}

// rateParts prices the buckets of window w's parts (ADR-130 amendment
// 2026-12-08):
//   - Each price's quantity per part goes through takeNegatives, so the
//     quantity it bills over its parts is max(0, its net), as with one part.
//   - Each version bills one line over the parts it was in force, priced
//     and rounded once. So a price no from_now version changed keeps one
//     line, and a window of one part bills each bucket as it was read.
//   - The usage no price took is added over the parts into one bucket.
//
// Buckets come in the order their prices were first read, versions in
// time order, the usage no price took last.
func (r rater) rateParts(w rateWindow, meter domain.Meter, parts []part) ([]ratedBucket, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	var order []string
	qty := map[string][]decimal.Decimal{} // price → quantity per part
	for k, pt := range parts {
		for _, agg := range pt.aggs {
			if agg.PriceID != "" && !slices.ContainsFunc(pt.prices, func(p domain.PlanPrice) bool { return p.ID == agg.PriceID }) {
				return nil, fmt.Errorf("usage of meter %s is claimed by price %s, which plan %s does not have in force then", w.meterID, agg.PriceID, w.planID)
			}
			q, ok := qty[agg.PriceID]
			if !ok {
				q = make([]decimal.Decimal, len(parts))
				qty[agg.PriceID] = q
				if agg.PriceID != "" {
					order = append(order, agg.PriceID)
				}
			}
			q[k] = q[k].Add(agg.Quantity)
		}
	}
	var out []ratedBucket
	add := func(iv usageInterval, price domain.PlanPrice, agg domain.ClaimedUsage) error {
		b, ok, err := r.rateBucket(rateWindow{planID: w.planID, meterID: w.meterID, iv: iv}, meter, price, agg)
		if ok {
			out = append(out, b)
		}
		return err
	}
	for _, id := range order {
		var runs []versionRun
		var q []decimal.Decimal
		for k, pt := range parts {
			i := slices.IndexFunc(pt.prices, func(p domain.PlanPrice) bool { return p.ID == id })
			if i < 0 {
				continue
			}
			q = append(q, qty[id][k])
			if n := len(runs); n > 0 && runs[n-1].price.VersionID == pt.prices[i].VersionID && runs[n-1].iv.end.Equal(pt.iv.start) {
				runs[n-1].iv.end = pt.iv.end
				runs[n-1].parts++
				continue
			}
			runs = append(runs, versionRun{price: pt.prices[i], iv: pt.iv, parts: 1})
		}
		total := takeNegatives(q)
		if total.IsNegative() {
			if err := add(usageInterval{runs[0].iv.start, runs[len(runs)-1].iv.end}, domain.PlanPrice{}, domain.ClaimedUsage{PriceID: id, Quantity: total}); err != nil {
				return out, err
			}
			continue
		}
		// q holds the price's parts in run order: each run takes its own.
		for _, run := range runs {
			sum := decimal.Zero
			for _, v := range q[:run.parts] {
				sum = sum.Add(v)
			}
			q = q[run.parts:]
			if err := add(run.iv, run.price, domain.ClaimedUsage{PriceID: id, Quantity: sum}); err != nil {
				return out, err
			}
		}
	}
	if q, ok := qty[""]; ok {
		total := decimal.Zero
		for _, v := range q {
			total = total.Add(v)
		}
		if err := add(usageInterval{parts[0].iv.start, parts[len(parts)-1].iv.end}, domain.PlanPrice{}, domain.ClaimedUsage{Quantity: total}); err != nil {
			return out, err
		}
	}
	return out, nil
}

// versionRun is the parts of a window, in a row, in which one version of a
// price was in force: the span iv and how many parts it covers.
type versionRun struct {
	price domain.PlanPrice
	iv    usageInterval
	parts int
}

// takeNegatives moves corrections between one price's quantities in its
// parts, in time order, and returns their total. A part below zero
// (corrections larger than its usage) takes from the same price's nearest
// earlier part, then its nearest later one, until it is at zero. The total is unchanged, so when it
// is not below zero no part is left below zero, and the price bills its net
// over the window, as with no part; only the rates of the parts differ.
func takeNegatives(q []decimal.Decimal) decimal.Decimal {
	take := func(i, j int) {
		if !q[j].IsPositive() {
			return
		}
		m := decimal.Min(q[j], q[i].Neg())
		q[j], q[i] = q[j].Sub(m), q[i].Add(m)
	}
	total := decimal.Zero
	for _, v := range q {
		total = total.Add(v)
	}
	for i := range q {
		for j := i - 1; j >= 0 && q[i].IsNegative(); j-- {
			take(i, j)
		}
		for j := i + 1; j < len(q) && q[i].IsNegative(); j++ {
			take(i, j)
		}
	}
	return total
}

// rateBucket prices one bucket of window w at price, the version that took
// it (unused for the usage no price took). ok is false for an empty bucket.
func (r rater) rateBucket(w rateWindow, meter domain.Meter, price domain.PlanPrice, agg domain.ClaimedUsage) (ratedBucket, bool, error) {
	qty := agg.Quantity
	if qty.IsZero() {
		return ratedBucket{}, false, nil
	}
	b := ratedBucket{w: w, meter: meter, agg: agg}
	// Return a bucket below zero as left out: corrections larger than its
	// usage in this window make it count as 0, and the rest of the invoice is
	// still billed (net_negative.go).
	if qty.IsNegative() {
		return b, true, nil
	}
	// Return the usage no price of the plan took as left out, with no price
	// (ADR-130 §4 step 7).
	if agg.PriceID == "" {
		return b, true, nil
	}
	amount, err := domain.ComputeAmountCents(price.PriceShape, qty)
	if err != nil {
		if r.site.preview != nil {
			return ratedBucket{}, false, fmt.Errorf("compute amount for meter %q price %s: %w", meter.EventName, price.ID, err)
		}
		return ratedBucket{}, false, fmt.Errorf("compute amount for meter %s price %s%s: %w", w.meterID, price.ID, r.site.on(), err)
	}
	b.priced, b.price, b.amount = true, price, amount
	return b, true, nil
}

// unitAmount is the line's amount over its quantity, rounded to a whole
// cent. A rated bucket's quantity is never zero.
func (b ratedBucket) unitAmount() int64 {
	return decimal.NewFromInt(b.amount).Div(b.agg.Quantity).RoundBank(0).IntPart()
}

// lineMatch is a price's dimension_match as a line carries it: nil for the
// catch-all, so a line that names no labels has none.
func lineMatch(p domain.PlanPrice) map[string]string {
	if len(p.DimensionMatch) == 0 {
		return nil
	}
	return p.DimensionMatch
}

// invoiceLine returns a priced bucket as an invoice line of the period close
// or the cancel, in the invoice currency, over the bucket's window. suffix
// ends the description: the cancel uses it to say why its window ended
// early.
func (b ratedBucket) invoiceLine(currency, suffix string) domain.InvoiceLineItem {
	start, end := b.w.iv.start, b.w.iv.end
	return domain.InvoiceLineItem{
		LineType:                 domain.LineTypeUsage,
		MeterID:                  b.w.meterID,
		MeterUnit:                b.meter.Unit,
		Description:              usageLineDescription(b.meter, b.price) + suffix,
		Quantity:                 b.agg.Quantity.IntPart(),
		QuantityDecimal:          b.agg.Quantity,
		UnitAmountCents:          b.unitAmount(),
		AmountCents:              b.amount,
		TotalAmountCents:         b.amount,
		Currency:                 currency,
		PricingMode:              string(domain.PricingPerUnit),
		PriceID:                  b.price.ID,
		DimensionMatch:           lineMatch(b.price),
		NominalUnitAmountDecimal: nominalRate(b.price),
		BillingPeriodStart:       &start,
		BillingPeriodEnd:         &end,
	}
}

// noteLeftOut records a bucket the period close or the cancel left out. It
// logs a WARN under prefix ("cycle" or "cancel") and adds the quantity:
//   - below zero: to belowZero, which the caller writes in the transaction
//     that commits its decision;
//   - unpriced: to unpriced, which the caller counts after that transaction
//     commits.
func (b ratedBucket) noteLeftOut(prefix string, sub domain.Subscription, unpriced unpricedUsage, belowZero netNegativeUsage) {
	qty := b.agg.Quantity
	if qty.IsNegative() {
		slog.Warn(prefix+": usage below zero after corrections — billed as 0",
			"meter", b.meter.EventName, "quantity", qty.String(), "subscription_id", sub.ID)
		belowZero.add(b.w.meterID, b.meter.EventName, b.meter.Name, qty, b.w.iv.start, b.w.iv.end)
		return
	}
	slog.Warn(prefix+": usage matched no price of its plan — not billed",
		"meter_id", b.w.meterID, "meter", b.meter.EventName, "plan_id", b.w.planID, "quantity", qty.String(), "subscription_id", sub.ID)
	unpriced.add(b.w.meterID, qty)
}

// previewLine returns a priced bucket as a preview line. Its description is
// the one invoiceLine gives the invoice line it predicts, without the
// cancel's suffix.
func (b ratedBucket) previewLine(currency string) PreviewLine {
	return PreviewLine{
		LineType:                 "usage",
		Description:              usageLineDescription(b.meter, b.price),
		MeterID:                  b.w.meterID,
		MeterUnit:                b.meter.Unit,
		PriceID:                  b.price.ID,
		PlanID:                   b.w.planID,
		DimensionMatch:           lineMatch(b.price),
		Currency:                 currency,
		Quantity:                 b.agg.Quantity,
		UnitAmountCents:          b.unitAmount(),
		AmountCents:              b.amount,
		PricingMode:              string(domain.PricingPerUnit),
		NominalUnitAmountDecimal: nominalRate(b.price),
	}
}

// previewWarning is a bucket left out, as a preview's warning.
func (b ratedBucket) previewWarning() string {
	qty := b.agg.Quantity
	if qty.IsNegative() {
		// Warn that the bucket counts as 0. This is a legitimate state, not a
		// pricing error: corrections can put a bucket's total below zero until
		// new usage overtakes it.
		return fmt.Sprintf("meter %q: net-negative usage so far (%s) after corrections — counted as 0", b.meter.EventName, qty.String())
	}
	// Warn that the usage is not billed, with its quantity: the operator needs
	// it to bill the usage by hand.
	return fmt.Sprintf("meter %q: %s %s matched no price of the plan — not billed", b.meter.EventName, qty.String(), b.meter.Unit)
}

// planMeter is one meter of one plan. It keys the usage windows that
// meterUsageIntervals builds.
type planMeter struct {
	planID, meterID string
}

// sortedPlanMeters is the keys of windows in meter id order, then plan id,
// so a failure names the same meter on every run and every retry.
func sortedPlanMeters(windows map[planMeter][]usageInterval) []planMeter {
	out := slices.Collect(maps.Keys(windows))
	sort.Slice(out, func(i, j int) bool {
		if out[i].meterID != out[j].meterID {
			return out[i].meterID < out[j].meterID
		}
		return out[i].planID < out[j].planID
	})
	return out
}

// rateWindows lists the windows of each (plan, meter), with touching or
// overlapping ones merged (mergeUsageIntervals), in sortedPlanMeters order.
func rateWindows(windows map[planMeter][]usageInterval) []rateWindow {
	var out []rateWindow
	for _, k := range sortedPlanMeters(windows) {
		for _, iv := range mergeUsageIntervals(windows[k]) {
			out = append(out, rateWindow{planID: k.planID, meterID: k.meterID, iv: iv})
		}
	}
	return out
}

// rateCloseUsage prices the usage of the period close or the cancel: each
// (plan, meter) over its windows, at the plan's pin in pins (the instant the
// plan's prices are read at for the period).
//   - Each priced bucket becomes a line in currency whose description ends
//     with suffix.
//   - Each bucket left out is logged under logPrefix and added to unpriced or
//     belowZero (noteLeftOut).
func (e *Engine) rateCloseUsage(ctx context.Context, sub domain.Subscription, src PriceSource, reads *windowUsage, site rateSite, windows map[planMeter][]usageInterval, pins periodPins, currency, suffix, logPrefix string, unpriced unpricedUsage, belowZero netNegativeUsage) ([]domain.InvoiceLineItem, int64, error) {
	r := rater{prices: closeMeters{PriceSource: src, meters: reads.meters}, reads: reads, site: site, pins: pins, tenantID: sub.TenantID}
	buckets, err := r.rateUsageWindows(ctx, rateWindows(windows))
	var lines []domain.InvoiceLineItem
	var subtotal int64
	for _, b := range buckets {
		if !b.priced {
			b.noteLeftOut(logPrefix, sub, unpriced, belowZero)
			continue
		}
		line := b.invoiceLine(currency, suffix)
		lines = append(lines, line)
		var addErr error
		if subtotal, addErr = addCents(subtotal, line.AmountCents); addErr != nil && err == nil {
			err = fmt.Errorf("usage subtotal: %w", addErr)
		}
	}
	if err != nil {
		return nil, 0, err
	}
	return lines, subtotal, nil
}

// ratePreviewUsage prices a preview's windows, each at its plan's pin in pins
// (the instant the plan's prices are read at for the period). Each line
// takes its plan's currency, and each bucket left out becomes a warning. A
// failure names the window's meter.
func (e *Engine) ratePreviewUsage(ctx context.Context, sub domain.Subscription, src PriceSource, windows map[planMeter][]usageInterval, pins periodPins, plans map[string]domain.Plan) ([]PreviewLine, []string, error) {
	site := rateSite{preview: func(w rateWindow, err error) error {
		return fmt.Errorf("preview meter %q: %w", w.meterID, err)
	}}
	r := rater{prices: src, reads: claimReads{usage: e.usage, tenantID: sub.TenantID, customerID: sub.CustomerID}, site: site, pins: pins, tenantID: sub.TenantID}
	buckets, err := r.rateUsageWindows(ctx, rateWindows(windows))
	if err != nil {
		return nil, nil, err
	}
	var (
		lines    []PreviewLine
		warnings []string
	)
	for _, b := range buckets {
		if b.priced {
			lines = append(lines, b.previewLine(plans[b.w.planID].Currency))
			continue
		}
		warnings = append(warnings, b.previewWarning())
	}
	return lines, warnings, nil
}
