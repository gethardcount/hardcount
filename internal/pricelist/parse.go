package pricelist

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

// rawList is a lists/*.yaml file as written. parseList checks it and
// turns it into a domain.PriceList, so the YAML form can change without
// changing the API's.
type rawList struct {
	Key         string        `yaml:"key"`
	Version     string        `yaml:"version"`
	Name        string        `yaml:"name"`
	Summary     string        `yaml:"summary"`
	Description string        `yaml:"description"`
	Meters      []rawMeter    `yaml:"meters"`
	Providers   []rawProvider `yaml:"providers"`
}

type rawMeter struct {
	EventName string `yaml:"event_name"`
	Name      string `yaml:"name"`
	Unit      string `yaml:"unit"`
}

// rawProvider is one provider's block of prices. Its name is what a request
// chooses, and the provider of the cost each price stands for.
type rawProvider struct {
	Name   string     `yaml:"name"`
	Prices []rawPrice `yaml:"prices"`
}

// rawPrice is one usage price of the list. It has no priority (the price
// with the most labels wins) and no currency: its rate is a US list price.
type rawPrice struct {
	Meter          string         `yaml:"meter"`
	DimensionMatch map[string]any `yaml:"dimension_match"`
	// UnitAmountCents is the per-unit rate in cents. It is read as a
	// string, so a sub-cent rate (for example 0.0003, which is $3.00 per 1M
	// tokens) parses into decimal.Decimal without loss.
	UnitAmountCents string `yaml:"unit_amount_cents"`
}

// keyPattern limits keys to lowercase identifiers, so they can go in
// URLs (`/v1/price-lists/{key}/plans`) without escaping.
var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// parseRate converts a list's rate in cents, written as a string, into a
// decimal. An empty value, a malformed one, or one outside the limits that a
// rate sent to the prices API takes (domain.CheckRate), fails the list
// load loudly, instead of pricing at zero without a word or failing when a
// plan is made.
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

// parseList reads YAML bytes, checks the structural invariants that the
// runtime relies on, and returns the canonical domain.PriceList. Each error
// is wrapped with the offending field name, so a malformed list in CI shows
// the exact line at boot.
func parseList(data []byte) (domain.PriceList, error) {
	var raw rawList
	// KnownFields refuses any key the raw structs do not declare. Without
	// it, a typo such as `dimension_matc` is dropped without a word, and
	// the field falls back to its zero value. The list would then write a
	// price its author did not.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return domain.PriceList{}, fmt.Errorf("yaml decode: %w", err)
	}

	if raw.Key == "" {
		return domain.PriceList{}, fmt.Errorf("missing required field: key")
	}
	if !keyPattern.MatchString(raw.Key) {
		return domain.PriceList{}, fmt.Errorf("invalid key %q (must match %s)", raw.Key, keyPattern)
	}
	if raw.Version == "" {
		return domain.PriceList{}, fmt.Errorf("price list %q: missing version", raw.Key)
	}
	if raw.Name == "" {
		return domain.PriceList{}, fmt.Errorf("price list %q: missing name", raw.Key)
	}

	out := domain.PriceList{
		Key:         raw.Key,
		Version:     raw.Version,
		Name:        raw.Name,
		Summary:     raw.Summary,
		Description: raw.Description,
	}

	meterKeys := make(map[string]struct{}, len(raw.Meters))
	for _, m := range raw.Meters {
		if m.EventName == "" || m.Name == "" {
			return domain.PriceList{}, fmt.Errorf("price list %q: meter missing event_name or name", raw.Key)
		}
		if _, dup := meterKeys[m.EventName]; dup {
			return domain.PriceList{}, fmt.Errorf("price list %q: duplicate meter event_name %q", raw.Key, m.EventName)
		}
		meterKeys[m.EventName] = struct{}{}
		out.Meters = append(out.Meters, domain.PriceListMeter(m))
	}

	if len(raw.Providers) == 0 {
		return domain.PriceList{}, fmt.Errorf("price list %q: has no providers", raw.Key)
	}
	for _, prov := range raw.Providers {
		if !keyPattern.MatchString(prov.Name) || slices.Contains(out.Providers, prov.Name) {
			return domain.PriceList{}, fmt.Errorf("price list %q: provider %q: want a lowercase name, once", raw.Key, prov.Name)
		}
		if len(prov.Prices) == 0 {
			return domain.PriceList{}, fmt.Errorf("price list %q: provider %q has no prices", raw.Key, prov.Name)
		}
		out.Providers = append(out.Providers, prov.Name)
		for i, rp := range prov.Prices {
			where := fmt.Sprintf("price list %q: provider %q: prices[%d]", raw.Key, prov.Name, i)
			price, err := parsePrice(where, rp, meterKeys)
			if err != nil {
				return domain.PriceList{}, err
			}
			price.Provider = prov.Name
			// Run the price writer's tie check (ADR-130 §4) over every
			// provider's prices, since one plan can hold them all, so a list
			// whose prices have no winner fails the load, not every request
			// for a plan.
			for _, prev := range out.Prices {
				if prev.Meter != price.Meter {
					continue
				}
				if domain.SameMatch(prev.DimensionMatch, price.DimensionMatch) {
					return domain.PriceList{}, fmt.Errorf("%s has the same labels %v as a %s price", where, price.DimensionMatch, prev.Provider)
				}
				if domain.PricesTie(prev.DimensionMatch, price.DimensionMatch) {
					return domain.PriceList{}, fmt.Errorf("%s %v and a %s price %v could take the same events with the same number of labels, so neither would win", where, price.DimensionMatch, prev.Provider, prev.DimensionMatch)
				}
			}
			out.Prices = append(out.Prices, price)
		}
	}
	return out, nil
}

// parsePrice checks one price of the list: a meter the list declares, labels
// that are non-empty strings, and a shape the prices API accepts.
func parsePrice(where string, rp rawPrice, meters map[string]struct{}) (domain.PriceListPrice, error) {
	if _, ok := meters[rp.Meter]; !ok {
		return domain.PriceListPrice{}, fmt.Errorf("%s: meter %q is not one of the list's meters", where, rp.Meter)
	}
	// Labels are strings (ADR-130 §1). An empty key or value, or a nested
	// one, can never match an event's labels, so the price would never
	// bill. The vocabulary is open, because operators send their own
	// labels. The LiteLLM mapper's tests check that the built-in catalogs
	// agree with the mapper.
	match := make(map[string]string, len(rp.DimensionMatch))
	for k, v := range rp.DimensionMatch {
		if strings.TrimSpace(k) == "" {
			return domain.PriceListPrice{}, fmt.Errorf("%s: dimension_match has an empty key", where)
		}
		val, ok := v.(string)
		if !ok {
			return domain.PriceListPrice{}, fmt.Errorf("%s: dimension_match[%q] must be a string, got %T", where, k, v)
		}
		if strings.TrimSpace(val) == "" {
			return domain.PriceListPrice{}, fmt.Errorf("%s: dimension_match[%q] is empty", where, k)
		}
		match[k] = val
	}
	unit, err := parseRate(where, "unit_amount_cents", rp.UnitAmountCents)
	if err != nil {
		return domain.PriceListPrice{}, err
	}
	return domain.PriceListPrice{Meter: rp.Meter, DimensionMatch: match, PriceShape: domain.PriceShape{UnitAmountCents: unit}}, nil
}
