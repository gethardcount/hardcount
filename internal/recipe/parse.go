package recipe

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/gethardcount/hardcount/internal/domain"
)

// rawRecipe is the shape recipes/*.yaml decodes into. It mirrors the YAML
// field names, and parseRecipe converts it to the canonical domain.Recipe.
// Keeping the YAML form separate keeps YAML tags out of domain.Recipe. It
// also lets the YAML schema change without leaking parse-only fields into
// the rest of the codebase.
//
// A recipe is catalog only (ADR-130 §15): meters, and plans with their
// prices. The removed sections are decoded only so parseRecipe can refuse
// each by name and say what replaced it.
type rawRecipe struct {
	Key         string `yaml:"key"`
	Version     string `yaml:"version"`
	Name        string `yaml:"name"`
	Summary     string `yaml:"summary"`
	Description string `yaml:"description"`
	// Replaces names the lists this one took over (domain.Recipe.Replaces).
	Replaces    []string      `yaml:"replaces"`
	Overridable []rawOverride `yaml:"overridable"`
	Meters      []rawMeter    `yaml:"meters"`
	Plans       []rawPlan     `yaml:"plans"`

	RatingRules  any `yaml:"rating_rules"`
	PricingRules any `yaml:"pricing_rules"`
	Dunning      any `yaml:"dunning"`
	Webhook      any `yaml:"webhook"`
}

type rawOverride struct {
	Key       string   `yaml:"key"`
	Type      string   `yaml:"type"`
	Default   any      `yaml:"default"`
	Enum      []string `yaml:"enum"`
	MaxLength int      `yaml:"max_length"`
	Pattern   string   `yaml:"pattern"`
}

type rawMeter struct {
	EventName string `yaml:"event_name"`
	Name      string `yaml:"name"`
	Unit      string `yaml:"unit"`
}

type rawPlan struct {
	Code      string        `yaml:"code"`
	Name      string        `yaml:"name"`
	Currency  string        `yaml:"currency"`
	Providers []rawProvider `yaml:"providers"`

	// Prices and Meters are decoded only to refuse them: a plan's prices
	// sit under their provider, and its meters are the meters it has a
	// price for.
	Prices any `yaml:"prices"`
	Meters any `yaml:"meters"`
}

// rawProvider is one provider's block of a plan's prices. Its name is what
// an install chooses, and the provider of the cost each price stands for.
type rawProvider struct {
	Name   string     `yaml:"name"`
	Prices []rawPrice `yaml:"prices"`
}

// rawPrice is one usage price of a plan. It has no priority (the
// price with the most labels wins) and no currency (it takes the plan's).
type rawPrice struct {
	Meter          string         `yaml:"meter"`
	DimensionMatch map[string]any `yaml:"dimension_match"`
	// UnitAmountCents is the per-unit rate in cents. It is read as a
	// string, so a sub-cent rate (for example 0.0003, which is $3.00 per 1M
	// tokens) parses into decimal.Decimal without loss.
	UnitAmountCents string `yaml:"unit_amount_cents"`

	// Priority and Currency are decoded only to refuse them by name.
	Priority any `yaml:"priority"`
	Currency any `yaml:"currency"`
}

// removedSections names each section a recipe no longer has and what
// replaced it (ADR-130 §15).
var removedSections = []struct {
	name, instead string
	present       func(r rawRecipe) bool
}{
	{"rating_rules", "put each rate on a price under its plan's prices", func(r rawRecipe) bool { return r.RatingRules != nil }},
	{"pricing_rules", "put each price under its plan's prices", func(r rawRecipe) bool { return r.PricingRules != nil }},
	{"dunning", "a recipe no longer creates a dunning policy, and Hardcount no longer retries failed payments", func(r rawRecipe) bool { return r.Dunning != nil }},
	{"webhook", "a recipe no longer creates a webhook endpoint; add one on the Webhooks page", func(r rawRecipe) bool { return r.Webhook != nil }},
}

// recipeKeyPattern limits keys to lowercase identifiers, so they can go in
// URLs (`/v1/recipes/{key}`) without escaping.
var recipeKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// parseRate converts a recipe's rate in cents, written as a string, into a
// decimal. An empty value, a malformed one, or one outside the limits that a
// rate sent to the prices API takes (domain.CheckRate), fails the recipe
// load loudly, instead of pricing at zero without a word or failing at
// install.
func parseRate(where, field, raw string) (decimal.Decimal, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return decimal.Zero, fmt.Errorf("%s: %s is required", where, field)
	}
	d, err := domain.ParseDecimalString(field, s)
	if err == nil {
		d, err = domain.CheckRate(field, d)
	}
	if err != nil {
		return decimal.Zero, fmt.Errorf("%s: invalid %s %q: %w", where, field, raw, err)
	}
	return d, nil
}

// parseRecipe reads YAML bytes, checks the structural invariants that the
// runtime relies on, and returns the canonical domain.Recipe. Each error is
// wrapped with the offending field name, so a malformed recipe in CI shows
// the exact line at boot.
func parseRecipe(data []byte) (domain.Recipe, error) {
	var raw rawRecipe
	// KnownFields refuses any key the raw structs do not declare. Without
	// it, a typo such as `base_bill_timming` is dropped without a word, and
	// the field falls back to its zero value. The recipe would then install
	// a policy its author did not write.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return domain.Recipe{}, fmt.Errorf("yaml decode: %w", err)
	}

	if raw.Key == "" {
		return domain.Recipe{}, fmt.Errorf("missing required field: key")
	}
	if !recipeKeyPattern.MatchString(raw.Key) {
		return domain.Recipe{}, fmt.Errorf("invalid key %q (must match %s)", raw.Key, recipeKeyPattern)
	}
	if raw.Version == "" {
		return domain.Recipe{}, fmt.Errorf("recipe %q: missing version", raw.Key)
	}
	if raw.Name == "" {
		return domain.Recipe{}, fmt.Errorf("recipe %q: missing name", raw.Key)
	}

	out := domain.Recipe{
		Key:         raw.Key,
		Version:     raw.Version,
		Name:        raw.Name,
		Summary:     raw.Summary,
		Description: raw.Description,
	}
	for _, k := range raw.Replaces {
		if !recipeKeyPattern.MatchString(k) || k == raw.Key || slices.Contains(out.Replaces, k) {
			return domain.Recipe{}, fmt.Errorf("recipe %q: replaces %q: want another list's key, once", raw.Key, k)
		}
		out.Replaces = append(out.Replaces, k)
	}

	overrideKeys := make(map[string]struct{}, len(raw.Overridable))
	for i, ov := range raw.Overridable {
		if ov.Key == "" {
			return domain.Recipe{}, fmt.Errorf("recipe %q: overridable[%d] missing key", raw.Key, i)
		}
		if _, dup := overrideKeys[ov.Key]; dup {
			return domain.Recipe{}, fmt.Errorf("recipe %q: duplicate overridable key %q", raw.Key, ov.Key)
		}
		if ov.Key == markupKey {
			return domain.Recipe{}, fmt.Errorf("recipe %q: overridable %q is built into every recipe; remove it", raw.Key, ov.Key)
		}
		overrideKeys[ov.Key] = struct{}{}
		switch ov.Type {
		case "string", "decimal":
		case "":
			return domain.Recipe{}, fmt.Errorf("recipe %q: overridable %q missing type", raw.Key, ov.Key)
		default:
			return domain.Recipe{}, fmt.Errorf("recipe %q: overridable %q has unsupported type %q", raw.Key, ov.Key, ov.Type)
		}
		decl := domain.RecipeOverride{
			Key: ov.Key, Type: ov.Type, Default: ov.Default,
			Enum: ov.Enum, MaxLength: ov.MaxLength, Pattern: ov.Pattern,
		}
		// A default its own rules refuse would fail every render, the
		// list of recipes included, so it fails the load.
		if _, err := checkOverrideValue(decl, decl.Default); err != nil {
			return domain.Recipe{}, fmt.Errorf("recipe %q: default of %q: %w", raw.Key, ov.Key, err)
		}
		out.Overridable = append(out.Overridable, decl)
	}
	// Every recipe takes a markup, last in its form. It is built in, not
	// written in each file, so a new recipe takes it too.
	out.Overridable = append(out.Overridable, domain.RecipeOverride{Key: markupKey, Type: "decimal", Default: "0"})

	meterKeys := make(map[string]struct{}, len(raw.Meters))
	for _, m := range raw.Meters {
		if m.EventName == "" || m.Name == "" {
			return domain.Recipe{}, fmt.Errorf("recipe %q: meter missing event_name or name", raw.Key)
		}
		if _, dup := meterKeys[m.EventName]; dup {
			return domain.Recipe{}, fmt.Errorf("recipe %q: duplicate meter event_name %q", raw.Key, m.EventName)
		}
		meterKeys[m.EventName] = struct{}{}
		out.Meters = append(out.Meters, domain.RecipeMeter(m))
	}

	for _, sec := range removedSections {
		if sec.present(raw) {
			return domain.Recipe{}, fmt.Errorf("recipe %q: the %s section is no longer accepted: %s", raw.Key, sec.name, sec.instead)
		}
	}

	// A recipe makes one plan, so "new customers get this plan" at install
	// names one plan (InstantiateOptions.DefaultForNewCustomers).
	if len(raw.Plans) != 1 {
		return domain.Recipe{}, fmt.Errorf("recipe %q: has %d plans, want one", raw.Key, len(raw.Plans))
	}
	for _, p := range raw.Plans {
		if p.Code == "" || p.Name == "" {
			return domain.Recipe{}, fmt.Errorf("recipe %q: plan missing code or name", raw.Key)
		}
		if p.Meters != nil {
			return domain.Recipe{}, fmt.Errorf("recipe %q: plan %q: meters is no longer accepted: a plan's meters are the meters its prices are on", raw.Key, p.Code)
		}
		if p.Prices != nil {
			return domain.Recipe{}, fmt.Errorf("recipe %q: plan %q: prices is no longer accepted: put each price under its provider in providers", raw.Key, p.Code)
		}
		if len(p.Providers) == 0 {
			return domain.Recipe{}, fmt.Errorf("recipe %q: plan %q: has no providers", raw.Key, p.Code)
		}
		plan := domain.RecipePlan{
			Code: p.Code, Name: p.Name, Currency: p.Currency,
		}
		for _, prov := range p.Providers {
			if !recipeKeyPattern.MatchString(prov.Name) || slices.Contains(out.Providers, prov.Name) {
				return domain.Recipe{}, fmt.Errorf("recipe %q: plan %q: provider %q: want a lowercase name, once", raw.Key, p.Code, prov.Name)
			}
			if len(prov.Prices) == 0 {
				return domain.Recipe{}, fmt.Errorf("recipe %q: plan %q: provider %q has no prices", raw.Key, p.Code, prov.Name)
			}
			out.Providers = append(out.Providers, prov.Name)
			for i, rp := range prov.Prices {
				where := fmt.Sprintf("recipe %q: plan %q: provider %q: prices[%d]", raw.Key, p.Code, prov.Name, i)
				price, err := parsePrice(where, rp, meterKeys)
				if err != nil {
					return domain.Recipe{}, err
				}
				price.Provider = prov.Name
				// Run the price writer's tie check (ADR-130 §4) over every
				// provider's prices, since one plan holds them all, so a
				// recipe whose prices have no winner fails the load, not
				// every install.
				for _, prev := range plan.Prices {
					if prev.Meter != price.Meter {
						continue
					}
					if domain.SameMatch(prev.DimensionMatch, price.DimensionMatch) {
						return domain.Recipe{}, fmt.Errorf("%s has the same labels %v as a %s price", where, price.DimensionMatch, prev.Provider)
					}
					if domain.PricesTie(prev.DimensionMatch, price.DimensionMatch) {
						return domain.Recipe{}, fmt.Errorf("%s %v and a %s price %v could take the same events with the same number of labels, so neither would win", where, price.DimensionMatch, prev.Provider, prev.DimensionMatch)
					}
				}
				plan.Prices = append(plan.Prices, price)
			}
		}
		out.Plans = append(out.Plans, plan)
	}

	if err := validateTemplateReferences(out, overrideKeys); err != nil {
		return domain.Recipe{}, err
	}

	return out, nil
}

// parsePrice checks one price of a plan: a meter the recipe declares, labels
// that are non-empty strings, and a shape the prices API accepts.
func parsePrice(where string, rp rawPrice, meters map[string]struct{}) (domain.RecipePrice, error) {
	if rp.Priority != nil {
		return domain.RecipePrice{}, fmt.Errorf("%s: priority is no longer accepted: the price with the most labels takes an event", where)
	}
	if rp.Currency != nil {
		return domain.RecipePrice{}, fmt.Errorf("%s: currency is no longer accepted: a price takes its plan's currency", where)
	}
	if _, ok := meters[rp.Meter]; !ok {
		return domain.RecipePrice{}, fmt.Errorf("%s: meter %q is not one of the recipe's meters", where, rp.Meter)
	}
	// Labels are strings (ADR-130 §1). An empty key or value, or a nested
	// one, can never match an event's labels, so the price would never
	// bill. The vocabulary is open, because operators send their own
	// labels. The LiteLLM mapper's tests check that the built-in catalogs
	// agree with the mapper.
	match := make(map[string]string, len(rp.DimensionMatch))
	for k, v := range rp.DimensionMatch {
		if strings.TrimSpace(k) == "" {
			return domain.RecipePrice{}, fmt.Errorf("%s: dimension_match has an empty key", where)
		}
		val, ok := v.(string)
		if !ok {
			return domain.RecipePrice{}, fmt.Errorf("%s: dimension_match[%q] must be a string, got %T", where, k, v)
		}
		if strings.TrimSpace(val) == "" {
			return domain.RecipePrice{}, fmt.Errorf("%s: dimension_match[%q] is empty", where, k)
		}
		match[k] = val
	}
	unit, err := parseRate(where, "unit_amount_cents", rp.UnitAmountCents)
	if err != nil {
		return domain.RecipePrice{}, err
	}
	return domain.RecipePrice{Meter: rp.Meter, DimensionMatch: match, PriceShape: domain.PriceShape{UnitAmountCents: unit}}, nil
}
