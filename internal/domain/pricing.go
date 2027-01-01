package domain

import (
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// PriceShape is how a price bills: quantity × UnitAmountCents (ADR-130). The
// rate is in cents and may have decimals (rateLimits), so $3.00 for 1,000,000
// tokens is "0.0003".
type PriceShape struct {
	UnitAmountCents decimal.Decimal `json:"unit_amount_cents"`
}

// PlanPrice is one usage price of a plan (ADR-130 §1): a meter, the events it
// takes (DimensionMatch) and its content. Its id is stable across content
// edits; the plan, meter and match are its identity and never change. The
// content is the price's version in force at one instant: the instant a
// reader asked for, or from now on for the API.
type PlanPrice struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id,omitempty"`
	PlanID   string `json:"plan_id"`
	MeterID  string `json:"meter_id"`
	// DimensionMatch is the labels an event must carry for the price to
	// take it. {} takes every event of the meter. Values are strings.
	DimensionMatch map[string]string `json:"dimension_match"`
	PriceShape
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is when the content in force was written.
	UpdatedAt time.Time `json:"updated_at"`
	// VersionID is the version this content is from. An invoice has one line
	// for each version (ADR-130).
	VersionID string `json:"-"`
}

// PlanPriceLatest is a price with its latest version: its content from now
// on, or Removed when that version removes the price.
type PlanPriceLatest struct {
	PlanPrice
	Removed bool
}

// ErrEffective is the answer to a price write whose effective is not one of
// the two a caller can choose.
var ErrEffective = errors.New("effective must be next_period (the default) or from_now")

// RequestedFromNow reads when a price change is to take effect (ADR-130). It
// returns false for "" and next_period, and true for from_now. Anything else
// is ErrEffective, which the API answers with a 400.
func RequestedFromNow(effective string) (bool, error) {
	switch effective {
	case "", "next_period":
		return false, nil
	case "from_now":
		return true, nil
	}
	return false, ErrEffective
}

// PricesFromPin is a plan's prices over a span of time (ADR-130): those in
// force at its start, the pin, and each from_now version written later in the
// span. Such a version counts from its ValidFrom, and splits its meter's span
// into parts there (PricesAt).
type PricesFromPin struct {
	// AtPin is the prices in force at the pin, in claim order.
	AtPin []PlanPrice
	// FromNow is the from_now versions after the pin, in ValidFrom order.
	FromNow []PriceVersion
}

// PriceVersion is one version of a price: the price with that version's
// content, or Removed.
type PriceVersion struct {
	PlanPrice
	ValidFrom time.Time
	Removed   bool
}

// PricesAt returns the prices of meterID in force in a part that starts at
// at, in claim order. Each price takes its latest from_now version with
// ValidFrom at or before at, or else its version at the pin: the part rule.
// A price whose version then is a removal is left out.
func (pp PricesFromPin) PricesAt(meterID string, at time.Time) []PlanPrice {
	byID := map[string]PriceVersion{}
	for _, p := range pp.AtPin {
		if p.MeterID == meterID {
			byID[p.ID] = PriceVersion{PlanPrice: p}
		}
	}
	for _, v := range pp.FromNow {
		if v.MeterID == meterID && !v.ValidFrom.After(at) {
			byID[v.ID] = v
		}
	}
	var out []PlanPrice
	for _, v := range byID {
		if !v.Removed {
			out = append(out, v.PlanPrice)
		}
	}
	ClaimOrder(out)
	return out
}

// PartStarts returns the instants strictly inside (from, to) at which a
// from_now version of one of meterID's prices takes effect, in order, each
// once. Only these split the meter's windows, so another meter keeps its
// reads and lines.
func (pp PricesFromPin) PartStarts(meterID string, from, to time.Time) []time.Time {
	var out []time.Time
	for _, v := range pp.FromNow {
		if v.MeterID != meterID || !v.ValidFrom.After(from) || !v.ValidFrom.Before(to) {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Equal(v.ValidFrom) {
			continue
		}
		out = append(out, v.ValidFrom)
	}
	return out
}

// Meters returns the meters the plan prices over the span, in id order: a
// meter with a price in force at the pin, or one a from_now version adds or
// edits a price of.
func (pp PricesFromPin) Meters() []string {
	seen := map[string]bool{}
	for _, p := range pp.AtPin {
		seen[p.MeterID] = true
	}
	for _, v := range pp.FromNow {
		if !v.Removed {
			seen[v.MeterID] = true
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// specificity is the number of labels the price names. Of the prices whose
// match an event's labels contain, the one with the most labels takes it.
func (p PlanPrice) specificity() int { return len(p.DimensionMatch) }

// The limits of a dimension_match (ADR-130 §1), checked at the one store
// writer and by the plan_prices CHECK.
const (
	MaxDimensionKeys      = 16
	MaxDimensionKeyLength = 100
)

// PricesTie reports whether two prices of one plan and meter could both take
// one event with the same number of labels: the same number of keys, and no
// key they share has different values. Labels alone don't pick a winner, so the
// second one written is refused (409 price_conflict). Identical matches tie
// too; the writer reports those as price_exists.
func PricesTie(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; ok && bv != av {
			return false
		}
	}
	return true
}

// SameMatch reports whether two matches name the same labels with the same
// values: the same price identity.
func SameMatch(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; !ok || bv != av {
			return false
		}
	}
	return true
}

// ClaimOrder sorts prices in the order in which they get an event: the most
// labels first, then the oldest, then the lowest ID. It is the same on every
// read, so an invoice's lines keep their order.
//
// Two prices that could both get an event are refused when the second is
// written (PricesTie). One case passes: a from_now change saved while a
// customer is being put on the plan. That customer can have the removed price
// and the new one until their period ends. The older one then gets the event,
// so it is billed once.
func ClaimOrder(prices []PlanPrice) {
	sort.SliceStable(prices, func(i, j int) bool {
		if a, b := prices[i].specificity(), prices[j].specificity(); a != b {
			return a > b
		}
		if !prices[i].CreatedAt.Equal(prices[j].CreatedAt) {
			return prices[i].CreatedAt.Before(prices[j].CreatedAt)
		}
		return prices[i].ID < prices[j].ID
	})
}

// Meter is a stream of usage events with one event_name. A period's usage is
// the sum of their quantities (ADR-130 §2).
type Meter struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id,omitempty"`
	// EventName is the event_name a usage event names this meter by.
	EventName string    `json:"event_name"`
	Name      string    `json:"name"`
	Unit      string    `json:"unit"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MeterUnitDisplayScale says how to show a meter's rate. Token rates are shown
// for 1M tokens, as every AI provider does, and all others for one unit. It
// returns the decimal places to shift the rate by, and the text after "per".
//
// unitScale in web-v2/src/lib/priceDisplay.ts does the same. Change both
// together: no test compares them.
func MeterUnitDisplayScale(unit string) (shift int32, per string) {
	switch u := strings.ToLower(strings.TrimSpace(unit)); u {
	case "tokens", "token":
		return 6, "1M tokens"
	default:
		return 0, ""
	}
}

// PlanStatus says whether a plan is active or archived.
type PlanStatus string

const (
	PlanActive   PlanStatus = "active"
	PlanArchived PlanStatus = "archived"
)

// Plan is what a subscription is billed on: usage prices (PlanPrice) in one
// currency, billed at the end of each period, a calendar month.
type Plan struct {
	ID          string     `json:"id"`
	TenantID    string     `json:"tenant_id,omitempty"`
	Code        string     `json:"code"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Currency    string     `json:"currency"`
	Status      PlanStatus `json:"status"`
	// DefaultForNewCustomers is true on the plan a new customer starts on
	// when the create names none. A mode has at most one, and it is active
	// (migrations 00285 and 00286).
	DefaultForNewCustomers bool      `json:"default_for_new_customers"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// UsageClaim is one price and the labels of the events it gets, for adding up
// usage (usage.Store.AggregateClaims). An event goes to the first claim in the
// list whose Match it has, so the list must be in ClaimOrder. An event that
// none gets is counted apart.
type UsageClaim struct {
	PriceID string            `json:"price_id"`
	Match   map[string]string `json:"match"`
}

// ClaimsOf is prices as claims, in the order given.
func ClaimsOf(prices []PlanPrice) []UsageClaim {
	out := make([]UsageClaim, 0, len(prices))
	for _, p := range prices {
		match := p.DimensionMatch
		if match == nil {
			match = map[string]string{}
		}
		out = append(out, UsageClaim{PriceID: p.ID, Match: match})
	}
	return out
}

// ClaimedUsage is one bucket of a meter's usage over a window: the events a
// price claimed, summed. PriceID "" is the
// unclaimed bucket, the events no price took.
type ClaimedUsage struct {
	PriceID  string          `json:"price_id,omitempty"`
	Quantity decimal.Decimal `json:"quantity"`
}

// errInvalidPricingConfig is returned when a price cannot bill a quantity: a
// negative quantity or rate.
var errInvalidPricingConfig = errors.New("invalid pricing config")

// ErrAmountOverflow means an amount does not fit in an int64. Callers must
// fail on it. Without it the amount could turn negative on an invoice.
var ErrAmountOverflow = errors.New("amount overflow: exceeds int64 range")

// maxInt64Decimal is math.MaxInt64 as a decimal.
var maxInt64Decimal = decimal.NewFromInt(math.MaxInt64)

// ComputeAmountCents returns the price of a quantity in whole cents. The
// quantity may have decimals, and only the result is rounded. Half a cent goes
// to the even cent, as everywhere in billing (money.MulDivRoundHalfToEven), so
// that many lines together are not rounded up.
func ComputeAmountCents(rule PriceShape, quantity decimal.Decimal) (int64, error) {
	if quantity.IsNegative() || rule.UnitAmountCents.IsNegative() {
		return 0, errInvalidPricingConfig
	}
	if quantity.IsZero() {
		return 0, nil
	}
	return decimalToCents(quantity.Mul(rule.UnitAmountCents))
}

// decimalToCents rounds to whole cents, half to even. It returns
// ErrAmountOverflow when the result does not fit in an int64.
func decimalToCents(d decimal.Decimal) (int64, error) {
	rounded := d.RoundBank(0)
	// A negative amount would pass the check below and end up on an invoice.
	// Callers pass none, so one here is a bug: fail.
	if rounded.IsNegative() {
		return 0, errInvalidPricingConfig
	}
	if rounded.GreaterThan(maxInt64Decimal) {
		return 0, ErrAmountOverflow
	}
	return rounded.IntPart(), nil
}

// RatedUsage is one bucket of a subscription's usage as billing prices it:
// the usage of one meter over a window that one price of the subscription's
// plan took, or that no price took (PriceID "").
type RatedUsage struct {
	PlanID         string
	MeterID        string
	PriceID        string
	DimensionMatch map[string]string
	Quantity       decimal.Decimal
	AmountCents    int64
	// UnitAmountDecimal is the per-unit price to show (decimal cents): the
	// same value the invoice line shows (ADR-054). Zero on a row no price
	// took.
	UnitAmountDecimal decimal.Decimal
	// BelowZero marks a bucket below zero after corrections: it bills 0.
	BelowZero bool
}

// RatedSubscription is a subscription's usage rated over a window, as the
// rater read it: each bucket, and every meter the subscription's plan
// prices (with usage or not).
type RatedSubscription struct {
	Usage    []RatedUsage
	MeterIDs []string
}
