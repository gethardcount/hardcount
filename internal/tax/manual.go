package tax

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/money"
)

// ManualProvider taxes every line at the one rate the tenant set. It does not
// look at the product or at where the customer is, and never decides by itself
// that a sale abroad is free of tax: guessed wrong, that makes wrong invoices.
// A tenant who needs that uses stripe_tax.
//
// An exempt or reverse-charge customer pays no tax, and the result says which,
// so the invoice prints the right notice.
type ManualProvider struct {
	rate    float64 // Percent rate (4-decimal precision). ADR-042/043.
	ratePPM int64   // Same rate scaled to parts-per-million (1 ppm = 0.0001%) for integer math without precision loss.
	taxName string
}

// NewManualProvider returns a provider with this rate, in percent with up to 4
// decimals, such as 8.875 (ADR-042, ADR-043). taxName is the name on the
// invoice's tax row, such as "VAT".
//
// It keeps the rate twice: as given, to show, and as a whole number of
// millionths, to calculate without rounding errors.
func NewManualProvider(rate float64, taxName string) *ManualProvider {
	if rate < 0 {
		rate = 0
	}
	return &ManualProvider{
		rate:    rate,
		ratePPM: int64(math.Round(rate * 10000)), // 8.875% → 88750 ppm
		taxName: taxName,
	}
}

func (*ManualProvider) Name() string { return "manual" }

func (m *ManualProvider) Calculate(_ context.Context, req Request) (*Result, error) {
	switch req.CustomerStatus {
	case StatusExempt:
		return exemptResult("manual", req, false, req.CustomerExemptReason), nil
	case StatusReverseCharge:
		return exemptResult("manual", req, true, ""), nil
	}

	// Refuse a line below zero. The split over the lines treats it as zero and
	// the total does not, so the line taxes would not add up to the total.
	// billing.taxRequestLines refuses one before this; the check is for other
	// callers.
	for i, li := range req.LineItems {
		if li.AmountCents < 0 {
			return nil, fmt.Errorf("tax: line %d (%q) has a negative amount (%d) — tax providers must be given net non-negative lines", i, li.Ref, li.AmountCents)
		}
	}

	lines := make([]ResultLine, len(req.LineItems))
	if m.ratePPM <= 0 || len(req.LineItems) == 0 {
		for i, li := range req.LineItems {
			lines[i] = ResultLine{Ref: li.Ref, NetAmountCents: li.AmountCents}
		}
		return &Result{Provider: "manual", Lines: lines}, nil
	}

	// Amounts are int64 cents, and each amount × rate is worked out in 128
	// bits (money.MulDiv*), so it is exact. The rate is at most 100%, so no
	// tax is more than its amount. Only the sum of the lines can be too large,
	// and that is an error.
	if m.ratePPM > 1_000_000 {
		return nil, fmt.Errorf("tax: manual rate %g%% is over 100%%", m.rate)
	}
	subtotal := int64(0)
	amounts := make([]int64, len(req.LineItems))
	for i, li := range req.LineItems {
		var err error
		if subtotal, err = domain.AddCents(subtotal, li.AmountCents); err != nil {
			return nil, fmt.Errorf("tax: the line amounts sum past int64 cents: %w", err)
		}
		amounts[i] = li.AmountCents
	}

	if req.TaxInclusive {
		return m.calculateInclusive(req, lines, amounts, subtotal)
	}
	return m.calculateExclusive(req, lines, amounts, subtotal)
}

// errTaxOverflow means a tax does not fit in int64. The checks above make that
// impossible. It is returned all the same, so a change that breaks them gives
// an error and not a wrong tax.
var errTaxOverflow = fmt.Errorf("tax: an amount does not fit int64 cents: %w", domain.ErrAmountOverflow)

// calculateExclusive adds tax on top of the line amounts.
func (m *ManualProvider) calculateExclusive(req Request, lines []ResultLine, amounts []int64, subtotal int64) (*Result, error) {
	if subtotal == 0 {
		for i, li := range req.LineItems {
			lines[i] = ResultLine{Ref: li.Ref, NetAmountCents: li.AmountCents}
		}
		return &Result{Provider: "manual", Lines: lines}, nil
	}

	// Calculate in millionths: 8.875% is 88,750, and tax = amount × rate ÷
	// 1,000,000.
	totalTax, ok := money.MulDivRoundHalfToEven(subtotal, m.ratePPM, 1_000_000)
	if !ok {
		return nil, errTaxOverflow
	}

	// Split the total over the lines by their exact shares, so the rounded
	// line taxes add up to it.
	lineTaxes, ok := distributeLargestRemainder(totalTax, amounts, m.ratePPM, 1_000_000)
	if !ok {
		return nil, errTaxOverflow
	}

	for i, li := range req.LineItems {
		lines[i] = ResultLine{
			Ref:            li.Ref,
			NetAmountCents: li.AmountCents,
			TaxAmountCents: lineTaxes[i],
			TaxRate:        m.rate, // ADR-042/043
			TaxName:        m.taxName,
		}
	}

	return m.wrap(totalTax, lines), nil
}

// calculateInclusive takes the tax out of line amounts that include it. A
// line's net is its amount less its tax, so nets and tax add up to the
// amounts.
func (m *ManualProvider) calculateInclusive(req Request, lines []ResultLine, amounts []int64, subtotal int64) (*Result, error) {
	if subtotal == 0 {
		for i, li := range req.LineItems {
			lines[i] = ResultLine{Ref: li.Ref, NetAmountCents: li.AmountCents}
		}
		return &Result{Provider: "manual", Lines: lines}, nil
	}

	// amount = net × (1 + rate), so net = amount ÷ (1 + rate), in millionths.
	denom := 1_000_000 + m.ratePPM
	taxableNet, ok := money.MulDivRoundHalfToEven(subtotal, 1_000_000, denom)
	if !ok {
		return nil, errTaxOverflow
	}
	totalTax := subtotal - taxableNet

	// Split the total over the lines by their exact shares, so the rounded
	// line taxes add up to it. No line's tax is more than its amount.
	lineTaxes, ok := distributeLargestRemainder(totalTax, amounts, m.ratePPM, denom)
	if !ok {
		return nil, errTaxOverflow
	}

	for i, li := range req.LineItems {
		lines[i] = ResultLine{
			Ref:            li.Ref,
			NetAmountCents: li.AmountCents - lineTaxes[i],
			TaxAmountCents: lineTaxes[i],
			TaxRate:        m.rate, // ADR-042/043
			TaxName:        m.taxName,
		}
	}

	return m.wrap(totalTax, lines), nil
}

func (m *ManualProvider) wrap(totalTax int64, lines []ResultLine) *Result {
	return &Result{
		Provider:      "manual",
		TotalTaxCents: totalTax,
		EffectiveRate: m.rate, // ADR-042/043
		TaxName:       m.taxName,
		Lines:         lines,
		Breakdowns: []Breakdown{{
			Name:        m.taxName,
			Rate:        m.rate,
			AmountCents: totalTax,
		}},
	}
}

// distributeLargestRemainder splits total over the lines, so that the parts
// add up to it exactly. Each line gets its share, bases[i]×mul/den, rounded
// down. The cents left over go one each to the lines that lost the most by
// rounding, the first of two equal ones first.
//
// total must be the sum of the exact shares rounded to a whole cent, so no
// more cents are left over than there are lines. ok is false when a share does
// not fit in int64.
func distributeLargestRemainder(total int64, bases []int64, mul, den int64) ([]int64, bool) {
	out := make([]int64, len(bases))
	if len(bases) == 0 || den <= 0 {
		return out, true
	}

	type rem struct {
		idx       int
		remainder int64
	}
	rems := make([]rem, len(bases))
	var allocated int64
	for i, b := range bases {
		q, r, ok := money.MulDivRem(max(b, 0), max(mul, 0), den)
		if !ok {
			return nil, false
		}
		out[i] = q
		rems[i] = rem{idx: i, remainder: r}
		allocated += out[i]
	}

	leftover := total - allocated
	sort.SliceStable(rems, func(a, b int) bool {
		if rems[a].remainder != rems[b].remainder {
			return rems[a].remainder > rems[b].remainder // largest remainder first
		}
		return rems[a].idx < rems[b].idx // tie → lowest index
	})
	for k := int64(0); k < leftover && int(k) < len(rems); k++ {
		out[rems[k].idx]++
	}

	return out, true
}

func (*ManualProvider) Commit(_ context.Context, _, _ string) (CommitResult, error) {
	return CommitResult{}, nil
}

// Reverse does nothing: no tax was recorded outside Hardcount. The empty
// result says there is nothing to save.
func (*ManualProvider) Reverse(_ context.Context, _ ReversalRequest) (*ReversalResult, error) {
	return &ReversalResult{}, nil
}
