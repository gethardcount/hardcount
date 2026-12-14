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
	// PlanID is the plan whose prices priced the line's window,
	// internal-only (json:"-").
	PlanID string `json:"-"`
	// NominalUnitAmountDecimal is the price's rate in decimal cents
	// (nominalRate): the rate the period close stamps on the same usage line
	// (ADR-054). It is not in the JSON (json:"-").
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
// PlanName is the subscription's plan. In the cycle estimate (previewCycle),
// the names of the other plans the period's stretches bill (a stretch is the
// time the subscription was on one plan) follow it, comma-separated: a plan
// an earlier Hardcount release changed away from in the middle of the
// period.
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
// with no period show. It builds the lines as the close does: usage over the
// close's per-meter windows (readPeriod).
func (e *Engine) previewCycle(ctx context.Context, sub domain.Subscription) (PreviewResult, error) {
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd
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

	result := PreviewResult{
		CustomerID:         sub.CustomerID,
		SubscriptionID:     sub.ID,
		PlanName:           plan.Name,
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodEnd,
		Lines:              []PreviewLine{},
		Warnings:           []string{},
		GeneratedAt:        e.clock.Now(ctx),
	}

	if asClose {
		return e.previewAsClose(ctx, sub, plans, periodStart, periodEnd, result)
	}

	// Usage lines, one per (window, price), priced by the rater (rate.go)
	// that prices the invoice. Each stretch of the window (the time the
	// subscription was on one plan) is priced by that plan's prices
	// (ADR-130 §9). readEstimate reads each plan's prices at its pin of the
	// current period, so a window is priced at the current period's prices,
	// from_now versions included (ADR-130 §10).
	//
	// A rating error fails the whole preview: a partial preview built from a
	// failed read would show a wrong total. Only two cases are warnings
	// instead (ratePreviewUsage):
	//   - usage no price takes;
	//   - a usage bucket below zero after corrections.
	rd, err := e.readEstimate(ctx, sub, plans, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: %w", err)
	}
	usageLines, warnings, err := e.ratePreviewUsage(ctx, sub, rd.src, rd.windows, rd.pins, plans)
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
// reads what the close reads: the period (readPeriod) and the invoice
// currency.
func (e *Engine) previewAsClose(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, periodStart, periodEnd time.Time, result PreviewResult) (PreviewResult, error) {
	currency, err := e.invoiceCurrency(ctx, sub, plans[sub.PlanID].Currency)
	if err != nil {
		return PreviewResult{}, err
	}
	// Note the caller's plans first: readPeriod adds every plan only a
	// stretch names (the plan a change due at the period end replaces, or one
	// changed away from mid-period), and those plans' names go on PlanName.
	known := make(map[string]bool, len(plans))
	for id := range plans {
		known[id] = true
	}
	rd, err := e.readPeriod(ctx, sub, plans, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: %w", err)
	}
	for _, id := range slices.Sorted(maps.Keys(plans)) {
		if !known[id] {
			result.PlanName += ", " + plans[id].Name
		}
	}
	usageLines, warnings, err := e.ratePreviewUsage(ctx, sub, rd.src, rd.windows, rd.pins, plans)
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
