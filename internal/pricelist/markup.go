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

// markupKey is the request field of the markup: a percent added to each
// price a list writes.
const markupKey = "markup_percent"

// maxMarkupPercent is the largest markup a list takes: 1000 makes each
// price eleven times its list price. Above it a slip such as 3000 for 30
// would write prices thirty-one times list.
var maxMarkupPercent = decimal.NewFromInt(1000)

// markupLimits bound the markup as a price amount is bounded. CheckDecimal
// decides them from the digits and the exponent, before any arithmetic: a
// value such as 1e-50000000 would otherwise take seconds to compare.
var markupLimits = domain.DecimalLimits{IntDigits: 18, Scale: 12}

// takeFromList returns two things. taken is the list with only the
// providers named, in the list's order and at list rates: the provider
// costs. raised is the same prices with the markup added: the plan's. Nil providers takes them all. It refuses an
// empty or unknown provider, a markup outside 0 to 1000, and one that makes
// a price Hardcount cannot hold, naming the request's field.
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
		// Cloned: the list is the registry's, shared by every request.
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

// markUp returns prices with each amount raised by markup percent: the list
// amount × (1 + markup ÷ 100), exact. A result a price cannot hold (more
// than 12 decimal places, or too large) is refused, naming the price, so
// nothing is rounded without a word. With no markup the prices are returned
// as they are, so they are written exactly as the list has them. The prices
// are copied, never changed in place: they are the registry's.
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
