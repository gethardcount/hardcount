package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// PreviewLine is one line of the invoice to come: one for each price with
// usage, or one for each rate when a from_now change split the period.
// DimensionMatch is the labels an event needs for this price, none for a price
// that takes every event. Quantity is a decimal string in the JSON, so no
// digit is lost.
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
	// PlanID is the plan that priced the line. It is not in the JSON.
	PlanID string `json:"-"`
	// NominalUnitAmountDecimal is the price's rate in cents, as the invoice
	// line will show it (nominalRate). It is not in the JSON.
	NominalUnitAmountDecimal *decimal.Decimal `json:"-"`
}

// PreviewTotal is the sum of the lines in one currency. The response has a
// list of them even for one currency, in the same shape as customer usage.
type PreviewTotal struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// PreviewResult is the answer of POST /v1/invoices/create_preview.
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

// previewCycle estimates the invoice of sub's current period from the usage so
// far. It reads the same period and currency as the invoice will (readPeriod).
//
// If any price cannot be worked out, the whole preview fails: without that
// part its total would be wrong. Usage no price takes, and usage below zero,
// are warnings instead.
func (e *Engine) previewCycle(ctx context.Context, sub domain.Subscription) (PreviewResult, error) {
	plan, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return PreviewResult{}, err
	}
	currency, err := e.invoiceCurrency(ctx, sub, plan.Currency)
	if err != nil {
		return PreviewResult{}, err
	}
	periodStart, periodEnd := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
	rd, err := e.readPeriod(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: %w", err)
	}
	lines, warnings, err := e.ratePreviewUsage(ctx, sub, rd, currency)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("preview: %w", err)
	}
	totals, err := computePreviewTotals(lines)
	if err != nil {
		return PreviewResult{}, err
	}
	return PreviewResult{
		CustomerID:         sub.CustomerID,
		SubscriptionID:     sub.ID,
		PlanName:           plan.Name,
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodEnd,
		// An empty list, never null in the JSON. The same goes for Warnings.
		Lines:       append([]PreviewLine{}, lines...),
		Totals:      totals,
		Warnings:    append([]string{}, warnings...),
		GeneratedAt: e.clock.Now(ctx),
	}, nil
}

// computePreviewTotals adds the lines up by currency, in the order the
// currencies first appear. A sum that does not fit is an error.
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
