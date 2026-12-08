package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// RecipeInstance is the stored record of a recipe instantiated for a tenant.
// The canonical entities a recipe creates (meters, and plans with their
// prices) live in their own domain tables. RecipeInstance tracks only the
// instantiation, so Hardcount can answer "is this recipe already installed?"
// idempotently. It also records what the apply created (CreatedObjects) for
// the dashboard's install badge. An apply only adds, and repeating it is
// idempotent: there is no force and no uninstall (ADR-085).
//
// See docs/dev/design/recipes.md.
type RecipeInstance struct {
	ID             string         `json:"id"`
	TenantID       string         `json:"tenant_id,omitempty"`
	RecipeKey      string         `json:"recipe_key"`
	RecipeVersion  string         `json:"recipe_version"`
	Overrides      map[string]any `json:"overrides"`
	CreatedObjects CreatedObjects `json:"created_objects"`
	CreatedAt      time.Time      `json:"created_at"`
	CreatedBy      string         `json:"created_by,omitempty"`
}

// RecipePlanRecord is a plan's record of the price list it follows
// (recipe_plans): the list and version it last took, the markup, the
// providers it takes, and the rate the list last wrote for each of its
// prices. A plan price whose rate differs from the one written here was set
// by a person, and a plan price with no entry is a person's too.
type RecipePlanRecord struct {
	PlanID        string
	TenantID      string
	RecipeKey     string
	RecipeVersion string
	MarkupPercent decimal.Decimal
	Providers     []string
	// WrittenRates maps a plan price id to the unit_amount_cents the list
	// last wrote for it.
	WrittenRates map[string]decimal.Decimal
}

// PlanPriceList names the price list a plan follows, from its record
// (RecipePlanRecord): the list and version it last took, the markup and
// the providers. The plan's page shows it beside Update prices.
type PlanPriceList struct {
	Key           string          `json:"key"`
	Version       string          `json:"version"`
	MarkupPercent decimal.Decimal `json:"markup_percent"`
	Providers     []string        `json:"providers"`
}

// CreatedObjects is the per-role map of entity IDs a recipe apply produced.
// It is stored as JSONB on recipe_instances.created_object_ids, and returned
// in the apply response so the dashboard can link to the new plan and meter.
// It is the ledger of what a recipe made: catalog objects only (ADR-130 §15).
// A recipe never creates customers, subscriptions or webhook endpoints.
type CreatedObjects struct {
	MeterIDs []string `json:"meter_ids,omitempty"`
	PlanIDs  []string `json:"plan_ids,omitempty"`
	PriceIDs []string `json:"price_ids,omitempty"`
}

// Recipe is the parsed, validated form of a recipe YAML file. It is loaded
// once at process boot from the embedded FS and held in the registry, and it
// is never changed after load. A recipe is catalog only (ADR-130 §15):
// meters, and plans with their prices.
//
// JSON tags use snake_case to match the rest of /v1/* and the wire
// contract in docs/dev/design/recipes.md.
type Recipe struct {
	Key         string           `json:"key"`
	Version     string           `json:"version"`
	Name        string           `json:"name"`
	Summary     string           `json:"summary"`
	Description string           `json:"description,omitempty"`
	Overridable []RecipeOverride `json:"overridable"`
	// Providers names the provider blocks of the recipe's plan, in file
	// order. An install takes all of them unless it names some.
	Providers []string `json:"providers"`
	// Replaces names the lists this one took over. An install of one of
	// them counts as an install of this one.
	Replaces []string `json:"replaces,omitempty"`

	Meters []RecipeMeter `json:"meters"`
	Plans  []RecipePlan  `json:"plans"`
}

// RecipeOverride is one override key declared in a recipe's `overridable`
// list. It drives validation at instantiate time, and the override form in
// the dashboard's preview dialog.
type RecipeOverride struct {
	Key       string   `json:"key"`
	Type      string   `json:"type"` // "string" or "decimal"
	Default   any      `json:"default"`
	Enum      []string `json:"enum,omitempty"`
	MaxLength int      `json:"max_length,omitempty"`
	Pattern   string   `json:"pattern,omitempty"`
}

// RecipeMeter is a meter a recipe declares.
type RecipeMeter struct {
	EventName string `json:"event_name"`
	Name      string `json:"name"`
	Unit      string `json:"unit"`
}

// RecipePlan is a plan a recipe declares, with its usage prices.
type RecipePlan struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
	// Prices are the plan's usage prices. Each takes the plan's currency.
	Prices []RecipePrice `json:"prices"`
}

// RecipePrice is one usage price of a recipe plan: the recipe meter it is
// on, the labels an event must carry, and its rate.
type RecipePrice struct {
	// Meter is the event_name of the recipe meter the price is on.
	Meter string `json:"meter"`
	// Provider is the provider block the price sits in.
	Provider       string            `json:"provider"`
	DimensionMatch map[string]string `json:"dimension_match"`
	PriceShape
}
