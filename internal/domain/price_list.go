package domain

import (
	"github.com/shopspring/decimal"
)

// PlanPriceListRecord is a plan's record of the price list it follows
// (plan_price_lists): the list and version it last took, the markup, the
// providers it takes, and the rate the list last wrote for each of its
// prices. A plan price whose rate differs from the one written here was set
// by a person, and a plan price with no entry is a person's too.
type PlanPriceListRecord struct {
	PlanID        string
	TenantID      string
	ListKey       string
	ListVersion   string
	MarkupPercent decimal.Decimal
	Providers     []string
	// WrittenRates maps a plan price id to the unit_amount_cents the list
	// last wrote for it.
	WrittenRates map[string]decimal.Decimal
}

// PlanPriceList is the part of a plan's PlanPriceListRecord that the API shows
// on the plan: the list's key and version, the markup and the providers. The
// record also holds the rates the list wrote.
type PlanPriceList struct {
	Key           string          `json:"key"`
	Version       string          `json:"version"`
	MarkupPercent decimal.Decimal `json:"markup_percent"`
	Providers     []string        `json:"providers"`
}

// PriceList is a set of rates built into Hardcount: the meters it prices and
// a rate for each model and kind of token, as GET /v1/price-lists answers it.
// It is parsed from a YAML file built into the binary, and never changes
// after it is loaded.
type PriceList struct {
	Key         string `json:"key"`
	Version     string `json:"version"`
	Name        string `json:"name"`
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
	// Providers names the list's provider blocks, in file order. A plan
	// takes the prices of all of them unless it names some.
	Providers []string         `json:"providers"`
	Meters    []PriceListMeter `json:"meters"`
	// Prices are the list's rates, in US cents, without a markup.
	Prices []PriceListPrice `json:"prices"`
}

// PriceListMeter is a meter a price list's prices are on.
type PriceListMeter struct {
	EventName string `json:"event_name"`
	Name      string `json:"name"`
	Unit      string `json:"unit"`
}

// PriceListPrice is one usage price of a list: the meter it is on, the labels
// an event must carry, and its rate.
type PriceListPrice struct {
	// Meter is the event_name of the list's meter the price is on.
	Meter string `json:"meter"`
	// Provider is the provider block the price sits in.
	Provider       string            `json:"provider"`
	DimensionMatch map[string]string `json:"dimension_match"`
	PriceShape
}
