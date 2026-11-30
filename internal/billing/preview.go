package billing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// PreviewLine is one line of an invoice preview. It has the shape of a line
// the period close writes to invoice_line_items, with two differences:
//
//   - Quantity is a decimal string in the JSON, at the full NUMERIC(38,12)
//     precision, so a fractional quantity such as GPU-hours keeps every digit.
//   - A meter gives one line per (window, price), with the price's id and
//     DimensionMatch (the events the price takes). A price with no
//     DimensionMatch (a catch-all) gives a line with none.
//
// See docs/dev/design/create-preview.md.
type PreviewLine struct {
	LineType        string            `json:"line_type"`
	Description     string            `json:"description"`
	MeterID         string            `json:"meter_id,omitempty"`
	MeterUnit       string            `json:"meter_unit,omitempty"`
	PriceID         string            `json:"price_id,omitempty"`
	DimensionMatch  map[string]string `json:"dimension_match,omitempty"`
	Currency        string            `json:"currency"`
	Quantity        decimal.Decimal   `json:"quantity"`
	UnitAmountCents int64             `json:"unit_amount_cents"`
	AmountCents     int64             `json:"amount_cents"`
	PricingMode     string            `json:"pricing_mode,omitempty"`
	// PlanID is the line's plan, internal-only (json:"-"): a base_fee line's,
	// or the plan whose prices priced a usage line's window. BaseBillTiming
	// is a base_fee line's timing.
	PlanID         string            `json:"-"`
	BaseBillTiming domain.BillTiming `json:"-"`
	// NominalUnitAmountDecimal is a per_unit price's configured rate in
	// decimal cents, after the customer's override (nominalRate): the rate
	// the period close stamps on the same usage line (ADR-054). It is nil on
	// a graduated or package line, which has no single rate, and on a
	// base_fee line. It is not in the JSON (json:"-").
	NominalUnitAmountDecimal *decimal.Decimal `json:"-"`
}

// PreviewTotal is one currency's roll-up across the preview's lines. We
// always emit a list (one entry per distinct currency) even when there's
// only one currency — consistent shape lets clients read totals[0]
// without branching on cardinality, and lines up with the customer-usage
// endpoint's totals shape so a single TS type covers both surfaces.
type PreviewTotal struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// PreviewResult is the response of POST /v1/invoices/create_preview.
// PlanName is the subscription's plan; the cycle estimate (previewCycle)
// reads it after any plan change due at the period end. In the cycle
// estimate, the names of the other plans the period's stretches bill (a
// stretch is the time the subscription was on one plan) follow it,
// comma-separated: the plan a change due at the period end replaces, which
// bills the elapsed period, or a plan an earlier Hardcount release changed
// away from in the middle of the period.
type PreviewResult struct {
	CustomerID         string         `json:"customer_id"`
	SubscriptionID     string         `json:"subscription_id"`
	PlanName           string         `json:"plan_name"`
	BillingPeriodStart time.Time      `json:"billing_period_start"`
	BillingPeriodEnd   time.Time      `json:"billing_period_end"`
	Lines              []PreviewLine  `json:"lines"`
	Totals             []PreviewTotal `json:"totals"`
	Warnings           []string       `json:"warnings"`
	GeneratedAt        time.Time      `json:"generated_at"`
}

// previewCycle estimates the invoice the period close will issue for sub's
// current period: the estimate the subscription page and create_preview
// with no period show. It builds the lines as the close does:
//   - base fees from closeBaseFeeLines, so a period shorter than a full
//     cycle that ends on a calendar boundary, or a period an earlier
//     Hardcount release's plan change split, prorates as on the invoice;
//   - usage over the close's per-meter windows (meterUsageIntervals).
func (e *Engine) previewCycle(ctx context.Context, sub domain.Subscription) (PreviewResult, error) {
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd
	// Apply in memory the plan change due at the period end, as the close
	// does before it reads plans (applyDueScheduledPlanChange), so the
	// estimate reads the plan the close will bill.
	sub = withDuePlanChange(sub, periodEnd)
	return e.previewWindow(ctx, sub, periodStart, periodEnd, true)
}

// previewWithWindow is the explicit-period variant, used by the
// create_preview service when the caller passes a custom window. Both
// variants converge in previewWindow so the per-line composition stays in
// one place.
func (e *Engine) previewWithWindow(ctx context.Context, sub domain.Subscription, periodStart, periodEnd time.Time) (PreviewResult, error) {
	return e.previewWindow(ctx, sub, periodStart, periodEnd, false)
}

// previewWindow composes the preview. asClose=true mirrors the cycle close
// for [periodStart, periodEnd] (previewCycle); asClose=false is the flat
// window estimate (previewWithWindow).
func (e *Engine) previewWindow(ctx context.Context, sub domain.Subscription, periodStart, periodEnd time.Time, asClose bool) (PreviewResult, error) {
	plans, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return PreviewResult{}, err
	}
	plan := plans[sub.PlanID]

	// ADR-031: a plan billed in advance moves the cycle invoice's period to
	// the upcoming one (engine.billOnePeriod does the same), so the preview
	// shows the period the invoice will. Totals are the same either way.
	invoiceStart, invoiceEnd := periodStart, periodEnd
	if plan.BaseBillTiming == domain.BillInAdvance {
		loc, err := e.tenantLocation(ctx, sub.TenantID)
		if err != nil {
			return PreviewResult{}, err
		}
		invoiceStart = periodEnd
		invoiceEnd = domain.NextBillingPeriodEnd(periodEnd, sub.BillingTime, plan.BillingInterval, loc, sub.BillingAnchorDay)
	}

	result := PreviewResult{
		CustomerID:         sub.CustomerID,
		SubscriptionID:     sub.ID,
		PlanName:           plan.Name,
		BillingPeriodStart: invoiceStart,
		BillingPeriodEnd:   invoiceEnd,
		Lines:              []PreviewLine{},
		Warnings:           []string{},
		GeneratedAt:        e.clock.Now(ctx),
	}

	if asClose {
		return e.previewAsClose(ctx, sub, plans, periodStart, periodEnd, result)
	}

	// The plan's base-fee line, quantity 1 at its whole amount. A plan billed
	// in advance bills the full upcoming fee, unprorated: BillOnCreateTx
	// already billed the partial first period. A plan billed in arrears
	// bills the previewed period.
	if plan.BaseAmountCents > 0 {
		desc := plan.Name + " - base fee"
		if plan.BaseBillTiming == domain.BillInAdvance {
			desc += " (in advance for upcoming period)"
		}
		result.Lines = append(result.Lines, PreviewLine{
			LineType:        "base_fee",
			Description:     desc,
			Currency:        plan.Currency,
			Quantity:        decimal.NewFromInt(1),
			UnitAmountCents: plan.BaseAmountCents,
			AmountCents:     plan.BaseAmountCents,
			PlanID:          plan.ID,
			BaseBillTiming:  plan.BaseBillTiming,
		})
	}

	// Usage lines, one per (window, price), priced by the rater (rate.go)
	// that prices the invoice. Each stretch of the window (the time the
	// subscription was on one plan) is priced by that plan's prices
	// (ADR-130 §9). Each plan's prices are read at its pin of the
	// subscription's current period (estimateSegments): the instant a plan's
	// prices are read at for a period. So an estimate over any window is
	// priced at the current period's prices, not at each past period's own
	// (ADR-130 §10); a price edited during the current period is not in it.
	//
	// A rating error fails the whole preview: a partial preview built from a
	// failed read would show a wrong total. Only two cases are warnings
	// instead (ratePreviewUsage):
	//   - usage no price takes;
	//   - a usage bucket below zero after corrections.
	stretches, pins, err := e.estimateSegments(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: resolve segments: %w", err)
	}
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return PreviewResult{}, err
	}
	src := e.prices()
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return PreviewResult{}, err
	}
	// A window starts at its stretch's start, or at the latest instant
	// strictly inside the stretch at which another subscription of the
	// customer stopped billing the meter (usageFloors.start), as at the
	// period close.
	floors, err := e.loadUsageFloors(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, err
	}
	usageLines, warnings, err := e.ratePreviewUsage(ctx, sub, src, meterUsageIntervals(stretches, planMeters, floors), pins, plans)
	if err != nil {
		return PreviewResult{}, err
	}
	result.Lines = append(result.Lines, usageLines...)
	result.Warnings = append(result.Warnings, warnings...)
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodEnd != nil &&
		(periodStart.Before(*sub.CurrentBillingPeriodStart) || periodEnd.After(*sub.CurrentBillingPeriodEnd)) {
		result.Warnings = append(result.Warnings,
			"Estimate at the current period's prices: usage outside the current billing period is priced as if it were billed now.")
	}

	if result.Totals, err = computePreviewTotals(result.Lines); err != nil {
		return PreviewResult{}, err
	}
	return result, nil
}

// previewAsClose builds, for previewCycle, the lines the period close would
// build for [periodStart, periodEnd] from the usage recorded so far. It
// reads what the close reads: the plan stretches from billing_intervals, the
// invoice currency and the tenant's time zone. It shares the base-fee math
// (closeBaseFeeLines) and the usage windows (meterUsageIntervals) with
// buildLineItems.
func (e *Engine) previewAsClose(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, periodStart, periodEnd time.Time, result PreviewResult) (PreviewResult, error) {
	loc, err := e.tenantLocation(ctx, sub.TenantID)
	if err != nil {
		return PreviewResult{}, err
	}
	currency, err := e.invoiceCurrency(ctx, sub, plans[sub.PlanID].Currency)
	if err != nil {
		return PreviewResult{}, err
	}
	src := e.prices()
	stretches, err := e.periodStretches(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: resolve segments: %w", err)
	}
	// Read the plans only a stretch names, as buildLineItems does, so their
	// stretches bill too: the plan a change due at the period end replaces,
	// or one changed away from in the middle of the period. Their names are
	// added to PlanName.
	known := make(map[string]bool, len(plans))
	for id := range plans {
		known[id] = true
	}
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return PreviewResult{}, err
	}
	for _, id := range slices.Sorted(maps.Keys(plans)) {
		if !known[id] {
			result.PlanName += ", " + plans[id].Name
		}
	}

	// The close runs at periodEnd; a scheduled cancel firing there skips
	// the upcoming in_advance base.
	terminal := shouldFireScheduledCancel(sub, periodEnd, periodEnd)
	baseLines, err := closeBaseFeeLines(sub, stretches, plans, periodStart, periodEnd, currency, loc, terminal)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: %w", err)
	}
	for _, bl := range baseLines {
		result.Lines = append(result.Lines, PreviewLine{
			LineType:        "base_fee",
			Description:     bl.line.Description,
			Currency:        bl.line.Currency,
			Quantity:        decimal.NewFromInt(bl.line.Quantity),
			UnitAmountCents: bl.line.UnitAmountCents,
			AmountCents:     bl.line.AmountCents,
			PlanID:          bl.plan.ID,
			BaseBillTiming:  bl.plan.BaseBillTiming,
		})
	}

	// Usage: each (plan, meter) over the windows the plan was on the
	// subscription, built as the close builds them (meterUsageIntervals). A
	// window starts at its stretch's start, or at the latest instant strictly
	// inside the stretch at which another subscription of the customer
	// stopped billing the meter (usageFloors.start). Each plan's prices are
	// read at its pin, the instant they are read at for the period (pinsOf).
	pins := pinsOf(sub, stretches, periodStart)
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return PreviewResult{}, err
	}
	floors, err := e.loadUsageFloors(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, err
	}
	usageLines, warnings, err := e.ratePreviewUsage(ctx, sub, src, meterUsageIntervals(stretches, planMeters, floors), pins, plans)
	if err != nil {
		return PreviewResult{}, err
	}
	for i := range usageLines {
		usageLines[i].Currency = currency
	}
	result.Lines = append(result.Lines, usageLines...)
	result.Warnings = append(result.Warnings, warnings...)

	if result.Totals, err = computePreviewTotals(result.Lines); err != nil {
		return PreviewResult{}, err
	}
	return result, nil
}

// computePreviewTotals groups each line's amount by currency and emits
// one PreviewTotal per distinct currency. Order is insertion-stable
// (first currency seen wins position 0) so the response is deterministic
// across calls. Mirrors the customer-usage computeTotals helper. A total
// past int64 is an error, never a wrapped figure.
func computePreviewTotals(lines []PreviewLine) ([]PreviewTotal, error) {
	bucket := map[string]int64{}
	var order []string
	for _, line := range lines {
		if line.Currency == "" {
			continue
		}
		if _, ok := bucket[line.Currency]; !ok {
			order = append(order, line.Currency)
		}
		sum, err := addCents(bucket[line.Currency], line.AmountCents)
		if err != nil {
			return nil, fmt.Errorf("preview total in %s: %w", line.Currency, err)
		}
		bucket[line.Currency] = sum
	}
	out := make([]PreviewTotal, 0, len(order))
	for _, cur := range order {
		out = append(out, PreviewTotal{Currency: cur, AmountCents: bucket[cur]})
	}
	return out, nil
}
