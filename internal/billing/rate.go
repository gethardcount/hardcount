package billing

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// This file prices a subscription period's usage, one way for every caller:
//   - the period close (buildLineItems) and a cancel's final invoice
//     (buildCancelLineItems);
//   - the invoice preview (previewCycle);
//   - the live credit balance (unbilledUsageCents);
//   - customer usage (RateCurrentPeriod, RateWindow).
//
// Each caller takes its window from readPeriod or readEstimate and words
// what was left out. The period close and the cancel log it and count it; a
// preview shows a warning.
//
// A window (UsageWindow) is the span of a period the subscription's plan
// bills its usage over. A subscription has one plan, so every meter the plan
// prices is billed over the same window, at that plan's prices.

// PriceSource reads the meters and plan prices that rateUsageWindows prices
// usage with. It is declared here, where it is used. planPrices implements
// it over the pricing store.
type PriceSource interface {
	// Meter is the meter whose usage is priced.
	Meter(ctx context.Context, tenantID, meterID string) (domain.Meter, error)
	// PlanPrices returns the plan's prices over the period from its pin
	// (domain.PricesFromPin): those in force at pin.At (the instant the
	// plan's prices are read at for the period), in claim order, and each
	// from_now version after it and before pin.Until.
	PlanPrices(ctx context.Context, tenantID, planID string, pin Pin) (domain.PricesFromPin, error)
}

// Pin is a plan's pin: the instant At its prices are read at for one
// billing period of a subscription (PinOf). Every window of the period, and
// every caller that prices the period, usage ingest included, reads the
// plan's prices at this one instant, so they all agree.
//
// Until is where the subscription's window in the period ends. A from_now
// version that takes effect after At and before Until splits its meter's
// window there (readParts). A version that
// takes effect after Until is outside the window. When Until is not after
// At, no from_now version is read.
type Pin struct {
	At, Until time.Time
}

// UsageWindow is a window: the span [From, To) of a billing period over
// which a subscription's plan, PlanID, bills its usage.
type UsageWindow struct {
	PlanID   string
	From, To time.Time
}

// empty reports whether w holds no time.
func (w UsageWindow) empty() bool { return !w.To.After(w.From) }

// WindowOf returns sub's window in [from, to): the part of it that sub's
// coverage, cov, holds. It is empty when cov holds none of it. Every reader
// of a subscription's usage, in the engine and in usage ingest, takes its
// window from here.
func WindowOf(sub domain.Subscription, cov domain.Coverage, from, to time.Time) UsageWindow {
	if cov.Start.After(from) {
		from = cov.Start
	}
	if cov.End != nil && cov.End.Before(to) {
		to = *cov.End
	}
	return UsageWindow{PlanID: sub.PlanID, From: from, To: to}
}

// PinOf returns the pin of sub's plan for the period that starts at
// periodStart, with w the subscription's window in that period:
//   - At is the later of periodStart and sub's started_at: a first period
//     starts at 00:00 of the day, before the plan started. A next_period
//     price change made after At applies from the next period; a from_now
//     one takes effect inside it (Pin).
//   - Until is where w ends. With no window, it is At, and no from_now
//     version is read.
func PinOf(sub domain.Subscription, periodStart time.Time, w UsageWindow) Pin {
	at := periodStart
	if sub.StartedAt != nil && sub.StartedAt.After(at) {
		at = *sub.StartedAt
	}
	until := w.To
	if w.empty() || until.Before(at) {
		until = at
	}
	return Pin{At: at.UTC(), Until: until.UTC()}
}

// planPrices is the PriceSource over the pricing store. It reads the plan's
// prices from a pin (the instant the plan's prices are read at for the
// period) once, and caches them for one rating: one pricing of a
// subscription's usage. So every window and part, and the read of the meters
// the windows are built for (readPlanAt), see one snapshot.
type planPrices struct {
	pricing PricingReader
	cache   map[planPin]domain.PricesFromPin
}

type planPin struct {
	planID string
	pin    Pin
}

func (p *planPrices) Meter(ctx context.Context, tenantID, meterID string) (domain.Meter, error) {
	return p.pricing.GetMeter(ctx, tenantID, meterID)
}

func (p *planPrices) PlanPrices(ctx context.Context, tenantID, planID string, pin Pin) (domain.PricesFromPin, error) {
	k := planPin{planID: planID, pin: pin}
	if got, ok := p.cache[k]; ok {
		return got, nil
	}
	got, err := p.pricing.PlanPricesFrom(ctx, tenantID, planID, pin.At, pin.Until)
	if err != nil {
		return domain.PricesFromPin{}, fmt.Errorf("prices of plan %s at %s: %w", planID, pin.At.Format(time.RFC3339), err)
	}
	p.cache[k] = got
	return got, nil
}

// readMeters reads each of meterIDs. An unreadable meter is an error: the
// billing run saves the failure on the subscription and tries again later.
func (e *Engine) readMeters(ctx context.Context, tenantID string, meterIDs []string) (map[string]domain.Meter, error) {
	meters := make(map[string]domain.Meter, len(meterIDs))
	for _, meterID := range meterIDs {
		m, err := e.pricing.GetMeter(ctx, tenantID, meterID)
		if err != nil {
			return nil, fmt.Errorf("get meter %s: %w", meterID, err)
		}
		meters[meterID] = m
	}
	return meters, nil
}

// rateWindow is the window (UsageWindow) of one meter, over which the
// plan's prices for the meter price its usage (meterWindows).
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

// rater prices one subscription's usage windows, each at the plan's pin:
// the instant its prices are read at for the period.
type rater struct {
	prices   PriceSource
	reads    usageReads
	site     rateSite
	pin      Pin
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
		pp, err := r.prices.PlanPrices(ctx, r.tenantID, w.planID, r.pin)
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

// rateParts prices the buckets of window w's parts. A part is a span of the
// window with one set of prices; a from_now price change starts a new part
// (readParts). It works in three steps:
//  1. qty: each price's quantity in each part. A part in which the price
//     was not in force has none.
//  2. For each price, in the order it was first read: runs are the parts in a
//     row in which one version of it was in force, and q is its quantity in
//     each of those parts, in run order. q and runs are built in one pass over
//     the parts in which the price is in force, so each run's parts are the
//     next run.parts entries of q. takeNegatives moves corrections between the
//     parts, so the price bills max(0, its net), as with one part. If the net
//     is below zero, one bucket over the whole span records it. Otherwise each
//     run takes its own parts' quantities from the front of q and bills one
//     line, priced and rounded once. So a price no from_now version changed
//     keeps one line, and a window of one part bills each bucket as it was
//     read.
//  3. The usage no price took is added over the parts into one bucket.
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
// earlier part, then its nearest later one, until it is at zero. The total
// is unchanged, so when it is not below zero no part is left below zero, and
// the price bills its net over the window, as with no part; only the rates
// of the parts differ.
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
	// Return a bucket below zero as left out. Ingest accepts negative
	// quantities as corrections, and they can be larger than the window's
	// usage. A negative quantity has no price, so the bucket counts as 0 and
	// the rest is still billed. The rule is per bucket: a meter's other
	// prices bill in full.
	if qty.IsNegative() {
		return b, true, nil
	}
	// Return the usage no price of the plan took as left out, with no price.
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

// noteLeftOut records a bucket the period close or the cancel left out, with
// a WARN under prefix ("cycle" or "cancel"). Usage below zero bills 0, and
// the log is its record. Unpriced usage is also added to unpriced, which the
// caller counts after its transaction commits.
func (b ratedBucket) noteLeftOut(prefix string, sub domain.Subscription, unpriced unpricedUsage) {
	qty := b.agg.Quantity
	if qty.IsNegative() {
		slog.Warn(prefix+": usage below zero after corrections — billed as 0",
			"meter_id", b.w.meterID, "meter", b.meter.EventName, "quantity", qty.String(), "subscription_id", sub.ID,
			"customer_id", sub.CustomerID, "from", b.w.iv.start.UTC(), "to", b.w.iv.end.UTC())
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

// meterWindows is window w of each of meters, in the order given: the
// windows a rating prices.
func meterWindows(w UsageWindow, meters []string) []rateWindow {
	if w.empty() {
		return nil
	}
	out := make([]rateWindow, 0, len(meters))
	for _, m := range meters {
		out = append(out, rateWindow{planID: w.PlanID, meterID: m, iv: usageInterval{start: w.From, end: w.To}})
	}
	return out
}

// rateCloseUsage prices the usage of the period close or the cancel: each
// window at the plan's pin (the instant its prices are read at for the
// period).
//   - Each priced bucket becomes a line in currency whose description ends
//     with suffix.
//   - Each bucket left out is logged under logPrefix, and unpriced usage is
//     added to unpriced (noteLeftOut).
func (e *Engine) rateCloseUsage(ctx context.Context, sub domain.Subscription, src PriceSource, reads *windowUsage, site rateSite, windows []rateWindow, pin Pin, currency, suffix, logPrefix string, unpriced unpricedUsage) ([]domain.InvoiceLineItem, int64, error) {
	r := rater{prices: closeMeters{PriceSource: src, meters: reads.meters}, reads: reads, site: site, pin: pin, tenantID: sub.TenantID}
	buckets, err := r.rateUsageWindows(ctx, windows)
	var lines []domain.InvoiceLineItem
	var subtotal int64
	for _, b := range buckets {
		if !b.priced {
			b.noteLeftOut(logPrefix, sub, unpriced)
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

// ratePreviewUsage prices a preview's windows at the plan's pin (the instant
// its prices are read at for the period). Each line is in currency, and each
// bucket left out becomes a warning. A failure names the window's meter.
func (e *Engine) ratePreviewUsage(ctx context.Context, sub domain.Subscription, src PriceSource, windows []rateWindow, pin Pin, currency string) ([]PreviewLine, []string, error) {
	site := rateSite{preview: func(w rateWindow, err error) error {
		return fmt.Errorf("preview meter %q: %w", w.meterID, err)
	}}
	r := rater{prices: src, reads: claimReads{usage: e.usage, tenantID: sub.TenantID, customerID: sub.CustomerID}, site: site, pin: pin, tenantID: sub.TenantID}
	buckets, err := r.rateUsageWindows(ctx, windows)
	if err != nil {
		return nil, nil, err
	}
	var (
		lines    []PreviewLine
		warnings []string
	)
	for _, b := range buckets {
		if b.priced {
			lines = append(lines, b.previewLine(currency))
			continue
		}
		warnings = append(warnings, b.previewWarning())
	}
	return lines, warnings, nil
}
