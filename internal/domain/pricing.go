package domain

import (
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// PricingMode is how an invoice line's usage was priced. Every price bills
// quantity × unit_amount_cents, so a new line says per_unit. A line built
// before migration 00277 can say graduated or package: those prices were
// removed then.
type PricingMode string

// PricingPerUnit is the mode of every usage line built now.
const PricingPerUnit PricingMode = "per_unit"

// PriceShape is how a price bills a quantity: quantity × UnitAmountCents
// (ADR-130 §3, as amended 2026-12-07). A plan price and a price version each
// carry one. The rate is in the currency's minor unit and carries decimals
// (rateLimits on write), so a sub-cent price bills exactly: $3.00 per
// 1,000,000 tokens is "0.0003" (Stripe's unit_amount_decimal model).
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
	// VersionID is the version whose content this is. An invoice bills one
	// line per version (ADR-130 §4, amendment 2026-12-08).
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

// RequestedFromNow reads the effective a price write asks for (ADR-130 §4,
// amendment 2026-12-08): "" or next_period, the default, is false; from_now
// is true. Anything else, now included, is ErrEffective, which the handler
// answers with a 400.
func RequestedFromNow(effective string) (bool, error) {
	switch effective {
	case "", "next_period":
		return false, nil
	case "from_now":
		return true, nil
	}
	return false, ErrEffective
}

// PricesFromPin is a plan's prices over a span that starts at its pin
// (ADR-130 §4, amendment 2026-12-08): the prices in force at the pin, and
// each from_now version written after the pin and inside the span. A
// from_now version counts from its ValidFrom, so on its meter it starts a
// part, a span priced by one set of versions (PricesAt).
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

// ClaimOrder sorts prices the way an event finds its price: the most labels
// first, then the oldest, then the lowest id. The order is the same on every
// read, so an invoice always lists its lines the same way.
//
// Two prices that could take the same event with the same number of labels
// (PricesTie) are refused when a price is written. One case gets past that
// check: a from_now change commits while a request to put a customer on the plan
// runs. The customer can then have a removed price and the new one until their
// period ends (ADR-130, amendment 2026-12-27). The older price takes the event,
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

// MeterUnitDisplayScale is the display-scale convention for a meter unit.
// Token rates are quoted per 1M tokens, which is how every AI provider and
// rate card lists them (Anthropic, OpenAI, Metronome). Everything else is
// quoted per single unit. It returns the decimal shift to apply to a
// per-unit rate, and the "per" label.
//
// The frontend twin is unitScale in web-v2/src/lib/priceDisplay.ts. Both
// mappings are kept tiny on purpose, and they must change together. Only
// the Go side has a test (TestMeterUnitDisplayScale). The TS twin has none,
// so a one-sided edit there fails nothing. Re-read this before touching
// either mapping.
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

// UsageClaim is one price's claim on a meter's events, for the usage
// aggregation (usage.Store.AggregateClaims). An event belongs to the first
// claim in the list whose Match its labels contain, so the list is in claim
// order (ClaimOrder); an event no claim takes is the unclaimed bucket.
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

// ErrAmountOverflow is returned when a pricing computation would exceed
// int64. Callers must treat it as a hard failure, because a silent wrap
// would emit a negative invoice line in production.
var ErrAmountOverflow = errors.New("amount overflow: exceeds int64 range")

// maxInt64Decimal caches a decimal copy of math.MaxInt64 for the overflow
// guard at the int64-cents conversion boundary.
var maxInt64Decimal = decimal.NewFromInt(math.MaxInt64)

// ComputeAmountCents prices a decimal quantity at the shape's unit rate and
// returns the result rounded to whole cents. The quantity is a decimal, so
// fractional usage (GPU-hours, cached-token ratios) keeps its precision, and
// the line is rounded once.
//
// Rounding is half-to-even (banker's rounding) at the cent. The engine uses
// the same convention elsewhere (money.MulDivRoundHalfToEven), and it is the IEEE
// 754 default. It keeps systematic bias low on bulk invoices.
func ComputeAmountCents(rule PriceShape, quantity decimal.Decimal) (int64, error) {
	if quantity.IsNegative() || rule.UnitAmountCents.IsNegative() {
		return 0, errInvalidPricingConfig
	}
	if quantity.IsZero() {
		return 0, nil
	}
	return decimalToCents(quantity.Mul(rule.UnitAmountCents))
}

// decimalToCents rounds a decimal cents value (possibly fractional after the
// quantity multiplication) to int64 with banker's rounding. It returns
// ErrAmountOverflow if the rounded value would exceed int64. A silent wrap
// would emit a negative invoice line in production, so it fails loudly.
func decimalToCents(d decimal.Decimal) (int64, error) {
	rounded := d.RoundBank(0)
	// A negative value is < MaxInt64, so it passes the overflow guard, and
	// IntPart() would silently emit a negative invoice line. That is the
	// exact fail-open this function exists to prevent. Callers only reach
	// here with non-negative amounts (quantity and rates are validated
	// >= 0), so a negative here is a logic error. Fail loudly instead of
	// billing a negative.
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
