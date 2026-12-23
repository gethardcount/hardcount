package pricelist

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// markupKey is the request field of the markup, the percent added to each
// list price.
const markupKey = "markup_percent"

// maxMarkupPercent is the largest markup allowed. It catches a slip such as
// 3000 for 30.
var maxMarkupPercent = decimal.NewFromInt(1000)

// markupLimits limit the markup's digits, as a price's are. CheckDecimal
// checks them before any arithmetic: a value such as 1e-50000000 would take
// seconds to compare.
var markupLimits = domain.DecimalLimits{IntDigits: 18, Scale: 12}

// takeFromList picks the providers named from the list, or all of them when
// providers is nil. taken is the list with only those, at list rates, which
// are the provider costs. raised is the same prices with the markup added,
// which are the plan's prices.
//
// It refuses an unknown provider, an empty list of them, a markup outside 0
// to 1000, and a markup that makes a price too long to store. The error names
// the request's field.
func takeFromList(list domain.PriceList, providers []string, markup decimal.Decimal) (taken domain.PriceList, raised []domain.PriceListPrice, err error) {
	if providers != nil {
		if len(providers) == 0 {
			return domain.PriceList{}, nil, errs.Invalid("providers", "name at least one provider, or leave providers out")
		}
		for _, n := range providers {
			if !slices.Contains(list.Providers, n) {
				return domain.PriceList{}, nil, errs.Invalid("providers", fmt.Sprintf("%q is not a provider of this list; it has %s", n, strings.Join(list.Providers, ", ")))
			}
		}
		// Copy them: every request shares the list in the registry.
		list.Providers = slices.DeleteFunc(slices.Clone(list.Providers), func(p string) bool { return !slices.Contains(providers, p) })
		list.Prices = slices.DeleteFunc(slices.Clone(list.Prices), func(p domain.PriceListPrice) bool { return !slices.Contains(providers, p.Provider) })
	}
	if markup.IsNegative() || markup.GreaterThan(maxMarkupPercent) {
		return domain.PriceList{}, nil, errs.Invalid(markupKey, fmt.Sprintf("must be from 0 to %s", maxMarkupPercent))
	}
	raised, err = markUp(list.Prices, markup)
	if err != nil {
		return domain.PriceList{}, nil, errs.Invalid(markupKey, err.Error())
	}
	return list, raised, nil
}

// markUp returns the prices with each amount × (1 + markup ÷ 100). The result
// is exact: if a price would be too large or need more than 12 decimal
// places, it returns an error that names the price, and rounds nothing. It
// never changes prices, which every request shares.
func markUp(prices []domain.PriceListPrice, markup decimal.Decimal) ([]domain.PriceListPrice, error) {
	if markup.IsZero() {
		return prices, nil
	}
	factor := decimal.NewFromInt(1).Add(markup.Shift(-2))
	out := make([]domain.PriceListPrice, len(prices))
	for i, p := range prices {
		raised := p.UnitAmountCents.Mul(factor)
		rate, err := domain.CheckRate("unit_amount_cents", raised)
		if err != nil {
			return nil, fmt.Errorf("a markup of %s%% makes the %s price for %s %s cents, which a price cannot hold (%w). A markup with fewer decimal places fits",
				markup, p.Meter, labelText(p.DimensionMatch), raised, err)
		}
		p.UnitAmountCents = rate
		out[i] = p
	}
	return out, nil
}

// labelText writes a price's labels as "k=v, k=v", in key order.
func labelText(match map[string]string) string {
	parts := make([]string, 0, len(match))
	for _, k := range slices.Sorted(maps.Keys(match)) {
		parts = append(parts, k+"="+match[k])
	}
	return strings.Join(parts, ", ")
}
