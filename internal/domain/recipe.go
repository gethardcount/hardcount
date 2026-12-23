package domain

import (
	"github.com/shopspring/decimal"
)

// RecipePlanRecord is a plan's record of the price list it follows
// (plan_price_lists): the list and version it last took, the markup, the
// providers it takes, and the rate the list last wrote for each of its
// prices. A plan price whose rate differs from the one written here was set
// by a person, and a plan price with no entry is a person's too.
type RecipePlanRecord struct {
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

// PlanPriceList names the price list a plan follows, from its record
// (RecipePlanRecord): the list and version it last took, the markup and
// the providers.
type PlanPriceList struct {
	Key           string          `json:"key"`
	Version       string          `json:"version"`
	MarkupPercent decimal.Decimal `json:"markup_percent"`
	Providers     []string        `json:"providers"`
}

// Recipe is a price list: the meters it prices and a rate for each model
// and kind of token, as GET /v1/price-lists answers it. It is parsed from a
// YAML file built into the binary, and never changes after it is loaded.
type Recipe struct {
	Key         string `json:"key"`
	Version     string `json:"version"`
	Name        string `json:"name"`
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
	// Providers names the list's provider blocks, in file order. A plan
	// takes the prices of all of them unless it names some.
	Providers []string      `json:"providers"`
	Meters    []RecipeMeter `json:"meters"`
	// Prices are the list's rates, in US cents, without a markup.
	Prices []RecipePrice `json:"prices"`
}

// RecipeMeter is a meter a price list's prices are on.
type RecipeMeter struct {
	EventName string `json:"event_name"`
	Name      string `json:"name"`
	Unit      string `json:"unit"`
}

// RecipePrice is one usage price of a list: the meter it is on, the labels
// an event must carry, and its rate.
type RecipePrice struct {
	// Meter is the event_name of the list's meter the price is on.
	Meter string `json:"meter"`
	// Provider is the provider block the price sits in.
	Provider       string            `json:"provider"`
	DimensionMatch map[string]string `json:"dimension_match"`
	PriceShape
}
