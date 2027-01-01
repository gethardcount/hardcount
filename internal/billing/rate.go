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

// This file prices a subscription's usage, one way for everything that shows
// or bills it: the invoice of a period or a cancel (buildLineItems), the
// preview (previewCycle), the live balance (unbilledUsageCents) and customer
// usage (RateCurrentPeriod, RateWindow).
//
// A window (UsageWindow) is the part of a period that the subscription's plan
// bills. A subscription has one plan, so every meter is billed over the same
// window, at that plan's prices. Each caller takes its window from readPeriod
// or readEstimate.
//
// Usage that is left out is logged and counted for an invoice, and is a
// warning in a preview.

// PriceSource reads the meters and the plan prices that usage is priced with.
// planPrices implements it.
type PriceSource interface {
	// Meter returns the meter.
	Meter(ctx context.Context, tenantID, meterID string) (domain.Meter, error)
	// PlanPrices returns the plan's prices at pin.At, in claim order, and each
	// from_now version after it and before pin.Until.
	PlanPrices(ctx context.Context, tenantID, planID string, pin Pin) (domain.PricesFromPin, error)
}

// Pin is the instant, At, that a plan's prices are read at for one billing
// period (PinOf). Everything that prices the period reads them at this
// instant, usage ingest included, so all of it agrees.
//
// Until is where the window ends. A from_now version between At and Until
// splits the window there (readParts), and a later one does not count. When
// Until is not after At, no from_now version is read.
type Pin struct {
	At, Until time.Time
}

// UsageWindow is the part of a billing period, [From, To), in which the plan
// PlanID bills a subscription's usage.
type UsageWindow struct {
	PlanID   string
	From, To time.Time
}

// empty reports whether w holds no time.
func (w UsageWindow) empty() bool { return !w.To.After(w.From) }

// WindowOf returns sub's window in [from, to): the part its coverage cov has.
// It is empty when that is none. Billing and usage ingest both take a window
// from here, so they agree.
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
// periodStart. w is the window in that period.
//
//   - At is the later of periodStart and started_at, because a first period
//     starts at 00:00, before the plan did. A price change after At counts
//     from the next period, or inside this one if it is from_now.
//   - Until is where w ends, or At when w is empty.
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

// planPrices is the PriceSource that reads from the pricing store. It reads a
// plan's prices once for each pin and keeps them while one subscription is
// priced, so every part of its usage sees the same prices.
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

// readMeters reads the meters. One that cannot be read is an error, and the
// next run tries the bill again.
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

// meterWindow is the window of one meter. All meters of a subscription start
// with the same one; that of a ratedBucket is only the part in which its price
// applied.
type meterWindow struct {
	planID  string
	meterID string
	iv      usageInterval
}

// closeMeters is a PriceSource whose meters were all read before pricing
// (readMeters).
type closeMeters struct {
	PriceSource
	meters map[string]domain.Meter
}

// Meter returns the meter from those already read. One that is missing is a
// bug, because every meter the plan prices was read (readPlanAt).
func (c closeMeters) Meter(_ context.Context, _, meterID string) (domain.Meter, error) {
	m, ok := c.meters[meterID]
	if !ok {
		return domain.Meter{}, fmt.Errorf("meter %s is not on the plan the close read", meterID)
	}
	return m, nil
}

// rateSite words an error for the caller. An invoice leaves estimate nil and
// gets the error as it is. A preview, the live balance and customer usage set
// it, to name the meter.
type rateSite struct {
	estimate func(w meterWindow, err error) error
}

// fail returns the error for window w, worded by estimate when it is set.
func (s rateSite) fail(w meterWindow, err error) error {
	if s.estimate != nil {
		return s.estimate(w, err)
	}
	return err
}

// rater prices one subscription's usage at one pin.
type rater struct {
	prices               PriceSource
	usage                UsageAggregator
	site                 rateSite
	pin                  Pin
	tenantID, customerID string
}

// ratedBucket is the usage that one version of a price took, or that no price
// took, with its amount. w is the time that version applied. Two kinds have no
// amount and are left out of the bill:
//
//   - usage no price takes (unpriced);
//   - usage below zero, because corrections (negative events) were larger than
//     it.
type ratedBucket struct {
	w      meterWindow
	meter  domain.Meter
	agg    domain.ClaimedUsage
	priced bool
	price  domain.PlanPrice // the version that prices it
	amount int64
}

// rateUsageWindows prices the windows in order and returns their buckets. On
// an error it also returns the buckets before it, so an invoice's caller can
// still log what they left out.
func (r rater) rateUsageWindows(ctx context.Context, windows []meterWindow) ([]ratedBucket, error) {
	var out []ratedBucket
	meters := map[string]domain.Meter{}
	for _, w := range windows {
		meter, ok := meters[w.meterID]
		if !ok {
			var err error
			if meter, err = r.prices.Meter(ctx, r.tenantID, w.meterID); err != nil {
				if r.site.estimate != nil {
					return out, r.site.fail(w, fmt.Errorf("get meter: %w", err))
				}
				return out, fmt.Errorf("get meter %s: %w", w.meterID, err)
			}
			meters[w.meterID] = meter
		}
		pp, err := r.prices.PlanPrices(ctx, r.tenantID, w.planID, r.pin)
		if err != nil {
			return out, r.site.fail(w, err)
		}
		parts, err := r.readParts(ctx, w, pp)
		if err != nil {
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

// part is a stretch of a window in which the meter's prices did not change,
// with the usage each price took.
type part struct {
	iv     usageInterval
	prices []domain.PlanPrice
	aggs   []domain.ClaimedUsage
}

// readParts splits window w where a from_now version of the meter's prices
// takes effect, and reads the usage of each part. It leaves out a part in
// which the plan has no price on the meter, because the plan does not bill the
// meter then.
func (r rater) readParts(ctx context.Context, w meterWindow, pp domain.PricesFromPin) ([]part, error) {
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
		aggs, err := r.usage.AggregateClaims(ctx, r.tenantID, r.customerID, w.meterID, domain.ClaimsOf(prices), iv.start, iv.end)
		if err != nil {
			return nil, fmt.Errorf("aggregate usage of meter %s [%v, %v): %w", w.meterID, iv.start, iv.end, err)
		}
		out = append(out, part{iv: iv, prices: prices, aggs: aggs})
	}
	return out, nil
}

// rateParts prices the usage of a window's parts:
//
//  1. It notes how much each price took in each part. In a part where the
//
// price
//
//	   did not apply, that is none.
//	2. It prices each price by itself. Corrections in one part first lower the
//	   usage of its other parts (takeNegatives), so the price bills its net,
//
// and
//
//	0 if that is negative. Parts in a row with the same version
//
// (versionRun)
//
//	   are added up and rounded once, so a price that did not change stays one
//	   line.
//	3. It adds up what no price took, over all parts.
//
// The buckets come in the order their prices were first read, each price's
// versions by time, with the usage no price took last.
func (r rater) rateParts(w meterWindow, meter domain.Meter, parts []part) ([]ratedBucket, error) {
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
		b, ok, err := r.rateBucket(meterWindow{planID: w.planID, meterID: w.meterID, iv: iv}, meter, price, agg)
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
		// q has the parts in the order of the runs: each run takes its own
		// from the front.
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

// versionRun is a number of parts in a row in which the same version of a
// price applied. iv is the time they cover.
type versionRun struct {
	price domain.PlanPrice
	iv    usageInterval
	parts int
}

// takeNegatives moves corrections between the parts of one price, and returns
// the total, which does not change. A part below zero takes from the nearest
// earlier part, then from the nearest later one, until it is at zero. So the
// price bills its net, as if the window had not been split; only the rates
// differ.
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

// rateBucket prices the usage agg at price. The bool is false when there is no
// usage.
func (r rater) rateBucket(w meterWindow, meter domain.Meter, price domain.PlanPrice, agg domain.ClaimedUsage) (ratedBucket, bool, error) {
	qty := agg.Quantity
	if qty.IsZero() {
		return ratedBucket{}, false, nil
	}
	b := ratedBucket{w: w, meter: meter, agg: agg}
	// Usage below zero counts as 0, and the customer's other usage is still
	// billed in full. Negative events are allowed, as corrections, and can be
	// larger than the usage they correct.
	if qty.IsNegative() {
		return b, true, nil
	}
	// No price took this usage, so it has no amount.
	if agg.PriceID == "" {
		return b, true, nil
	}
	amount, err := domain.ComputeAmountCents(price.PriceShape, qty)
	if err != nil {
		if r.site.estimate != nil {
			return ratedBucket{}, false, fmt.Errorf("compute amount for meter %q price %s: %w", meter.EventName, price.ID, err)
		}
		return ratedBucket{}, false, fmt.Errorf("compute amount for meter %s price %s: %w", w.meterID, price.ID, err)
	}
	b.priced, b.price, b.amount = true, price, amount
	return b, true, nil
}

// unitAmount is the amount divided by the quantity, rounded to whole cents.
// The quantity of a priced bucket is never zero.
func (b ratedBucket) unitAmount() int64 {
	return decimal.NewFromInt(b.amount).Div(b.agg.Quantity).RoundBank(0).IntPart()
}

// lineMatch is the labels of a price, or nil for a price that takes every
// event.
func lineMatch(p domain.PlanPrice) map[string]string {
	if len(p.DimensionMatch) == 0 {
		return nil
	}
	return p.DimensionMatch
}

// invoiceLine returns the bucket as an invoice line. suffix ends its
// description: a cancel uses it to say why the time is short.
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
		PriceID:                  b.price.ID,
		DimensionMatch:           lineMatch(b.price),
		NominalUnitAmountDecimal: nominalRate(b.price),
		BillingPeriodStart:       &start,
		BillingPeriodEnd:         &end,
	}
}

// noteLeftOut logs usage that an invoice leaves out. prefix is "cycle" or
// "cancel". Usage no price took is also added to unpriced, which the caller
// counts once its transaction has committed.
func (b ratedBucket) noteLeftOut(prefix string, sub domain.Subscription, unpriced unpricedUsage) {
	qty := b.agg.Quantity
	if qty.IsNegative() {
		slog.Warn(prefix+": usage below zero after corrections — billed as 0",
			"meter_id", b.w.meterID, "meter", b.meter.EventName, "price_id", b.agg.PriceID, "quantity", qty.String(),
			"subscription_id", sub.ID, "customer_id", sub.CustomerID, "from", b.w.iv.start.UTC(), "to", b.w.iv.end.UTC())
		return
	}
	slog.Warn(prefix+": usage matched no price of its plan — not billed",
		"meter_id", b.w.meterID, "meter", b.meter.EventName, "plan_id", b.w.planID, "quantity", qty.String(), "subscription_id", sub.ID)
	unpriced.add(b.w.meterID, qty)
}

// previewLine returns the bucket as a preview line, with the description its
// invoice line will have.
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
		NominalUnitAmountDecimal: nominalRate(b.price),
	}
}

// previewWarning is the preview's warning for usage that is left out.
func (b ratedBucket) previewWarning() string {
	qty := b.agg.Quantity
	if qty.IsNegative() {
		// This is no error: new usage can bring it above zero again.
		return fmt.Sprintf("meter %q: net-negative usage so far (%s) after corrections — counted as 0", b.meter.EventName, qty.String())
	}
	// Give the quantity, so the operator can bill it by hand.
	return fmt.Sprintf("meter %q: %s %s matched no price of the plan — not billed", b.meter.EventName, qty.String(), b.meter.Unit)
}

// meterWindows returns window w for each of meters, in the same order.
func meterWindows(w UsageWindow, meters []string) []meterWindow {
	if w.empty() {
		return nil
	}
	out := make([]meterWindow, 0, len(meters))
	for _, m := range meters {
		out = append(out, meterWindow{planID: w.PlanID, meterID: m, iv: usageInterval{start: w.From, end: w.To}})
	}
	return out
}

// rateCloseUsage prices the usage of an invoice. It returns a line for each
// priced bucket, in currency, its description ending with suffix. What is left
// out is logged under logPrefix (noteLeftOut).
func (e *Engine) rateCloseUsage(ctx context.Context, sub domain.Subscription, rd periodRead, meters map[string]domain.Meter, currency, suffix, logPrefix string, unpriced unpricedUsage) ([]domain.InvoiceLineItem, int64, error) {
	r := rater{prices: closeMeters{PriceSource: rd.src, meters: meters}, usage: e.usage, pin: rd.pin, tenantID: sub.TenantID, customerID: sub.CustomerID}
	buckets, err := r.rateUsageWindows(ctx, rd.windows)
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

// ratePreviewUsage prices a preview. It returns a line for each priced bucket,
// in currency, and a warning for each one left out. An error names the meter.
func (e *Engine) ratePreviewUsage(ctx context.Context, sub domain.Subscription, src PriceSource, windows []meterWindow, pin Pin, currency string) ([]PreviewLine, []string, error) {
	site := rateSite{estimate: func(w meterWindow, err error) error {
		return fmt.Errorf("preview meter %q: %w", w.meterID, err)
	}}
	r := rater{prices: src, usage: e.usage, site: site, pin: pin, tenantID: sub.TenantID, customerID: sub.CustomerID}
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
