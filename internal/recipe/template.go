package recipe

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// renderRecipe applies overrides to every template-bearing string in r,
// and returns a copy with all `{{ .X }}` substitutions resolved and each
// price raised by the markup (markUp). v1 supports plain substitution only:
// no conditionals, no loops and no functions. The override map lays the
// caller's overrides over the recipe's declared defaults.
func renderRecipe(r domain.Recipe, overrides map[string]any) (domain.Recipe, error) {
	merged, err := mergeOverrides(r, overrides)
	if err != nil {
		return domain.Recipe{}, err
	}

	out := r
	out.Overridable = nil // overrides are an input, not part of rendered output

	apply := func(s string) (string, error) {
		if s == "" || !strings.Contains(s, "{{") {
			return s, nil
		}
		t, err := template.New("recipe").Option("missingkey=error").Parse(s)
		if err != nil {
			return "", fmt.Errorf("template parse: %w", err)
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, merged); err != nil {
			return "", fmt.Errorf("template execute: %w", err)
		}
		return buf.String(), nil
	}

	out.Name, err = apply(out.Name)
	if err != nil {
		return domain.Recipe{}, err
	}
	out.Summary, err = apply(out.Summary)
	if err != nil {
		return domain.Recipe{}, err
	}
	out.Description, err = apply(out.Description)
	if err != nil {
		return domain.Recipe{}, err
	}

	markup, err := markupOf(merged)
	if err != nil {
		return domain.Recipe{}, err
	}

	out.Plans = append([]domain.RecipePlan(nil), r.Plans...)
	for i, p := range out.Plans {
		if out.Plans[i].Code, err = apply(p.Code); err != nil {
			return domain.Recipe{}, err
		}
		if out.Plans[i].Name, err = apply(p.Name); err != nil {
			return domain.Recipe{}, err
		}
		if out.Plans[i].Currency, err = apply(p.Currency); err != nil {
			return domain.Recipe{}, err
		}
		if out.Plans[i].Prices, err = markUp(p.Prices, markup); err != nil {
			return domain.Recipe{}, err
		}
	}

	return out, nil
}

// chooseProviders returns r with only the prices of the providers named,
// and Providers set to them in the recipe's order. Naming none takes them
// all. A name the recipe has no block for is refused, naming the ones it
// has.
func chooseProviders(r domain.Recipe, names []string) (domain.Recipe, error) {
	if len(names) == 0 {
		return r, nil
	}
	for _, n := range names {
		if !slices.Contains(r.Providers, n) {
			return domain.Recipe{}, fmt.Errorf("%q is not a provider of this list; it has %s", n, strings.Join(r.Providers, ", "))
		}
	}
	out := r
	out.Providers = slices.DeleteFunc(slices.Clone(r.Providers), func(p string) bool { return !slices.Contains(names, p) })
	out.Plans = make([]domain.RecipePlan, len(r.Plans))
	for i, p := range r.Plans {
		p.Prices = slices.DeleteFunc(slices.Clone(p.Prices), func(rp domain.RecipePrice) bool { return !slices.Contains(names, rp.Provider) })
		out.Plans[i] = p
	}
	return out, nil
}

// markupKey is the choice every recipe takes (parseRecipe adds it): a
// markup in percent on each price the recipe writes.
const markupKey = "markup_percent"

// maxMarkupPercent is the largest markup a recipe takes: 1000 makes each
// price eleven times its list price. Above it a slip such as 3000 for 30
// would install prices thirty-one times list.
var maxMarkupPercent = decimal.NewFromInt(1000)

// markupOf reads the markup from the merged overrides, and refuses one
// under 0, which would write prices under list (under -100, negative ones),
// or over maxMarkupPercent.
func markupOf(merged map[string]any) (decimal.Decimal, error) {
	m, _ := merged[markupKey].(decimal.Decimal)
	if m.IsNegative() || m.GreaterThan(maxMarkupPercent) {
		return decimal.Decimal{}, fmt.Errorf("override %q must be from 0 to %s, got %s", markupKey, maxMarkupPercent, m)
	}
	return m, nil
}

// markupChosen returns the markup the overrides choose for r, or its
// default.
func markupChosen(r domain.Recipe, overrides map[string]any) (decimal.Decimal, error) {
	merged, err := mergeOverrides(r, overrides)
	if err != nil {
		return decimal.Decimal{}, err
	}
	return markupOf(merged)
}

// markUp returns prices with each amount raised by markup percent: the list
// amount × (1 + markup ÷ 100), exact. A result a price cannot hold (more
// than 12 decimal places, or too large) is refused, naming the price, so
// nothing is rounded without a word. With no markup the prices are returned
// as they are, so they are written exactly as the recipe lists them. The
// prices are copied, never changed in place: they are the registry's.
func markUp(prices []domain.RecipePrice, markup decimal.Decimal) ([]domain.RecipePrice, error) {
	if markup.IsZero() {
		return prices, nil
	}
	factor := decimal.NewFromInt(1).Add(markup.Shift(-2))
	out := make([]domain.RecipePrice, len(prices))
	for i, p := range prices {
		raise := func(field string, d decimal.Decimal) (decimal.Decimal, error) {
			r, err := domain.CheckRate(field, d.Mul(factor))
			if err != nil {
				return decimal.Decimal{}, fmt.Errorf("a markup of %s%% makes the %s price for %s %s cents, which a price cannot hold (%w). A markup with fewer decimal places fits",
					markup, p.Meter, labelText(p.DimensionMatch), d.Mul(factor), err)
			}
			return r, nil
		}
		var err error
		if p.UnitAmountCents, err = raise("unit_amount_cents", p.UnitAmountCents); err != nil {
			return nil, err
		}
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

// mergeOverrides validates each caller-supplied override against the
// recipe's `overridable` declarations. It returns a complete map: defaults
// for the keys the caller left out, and validated values for the keys it
// sent. An unknown override key is an error, because ignoring it without a
// word would hide a typo made in the dashboard.
func mergeOverrides(r domain.Recipe, overrides map[string]any) (map[string]any, error) {
	allowed := make(map[string]domain.RecipeOverride, len(r.Overridable))
	for _, ov := range r.Overridable {
		allowed[ov.Key] = ov
	}

	for k := range overrides {
		if _, ok := allowed[k]; !ok {
			return nil, fmt.Errorf("unknown override key %q for recipe %q", k, r.Key)
		}
	}

	out := make(map[string]any, len(allowed))
	for _, ov := range r.Overridable {
		v, ok := overrides[ov.Key]
		if !ok {
			v = ov.Default
		}
		checked, err := checkOverrideValue(ov, v)
		if err != nil {
			return nil, err
		}
		out[ov.Key] = checked
	}
	return out, nil
}

// checkOverrideValue checks v against ov and returns the value to render
// with: a decimal choice as a decimal.Decimal, anything else as it is.
func checkOverrideValue(ov domain.RecipeOverride, v any) (any, error) {
	switch ov.Type {
	case "decimal":
		return overrideDecimal(ov.Key, v)
	case "string":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("override %q must be a string, got %s", ov.Key, kindOf(v))
		}
		if ov.MaxLength > 0 && len(s) > ov.MaxLength {
			return nil, fmt.Errorf("override %q exceeds max length %d", ov.Key, ov.MaxLength)
		}
		if len(ov.Enum) > 0 {
			found := false
			for _, e := range ov.Enum {
				if s == e {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("override %q value %q not in allowed enum %v", ov.Key, s, ov.Enum)
			}
		}
		if ov.Pattern != "" {
			re, err := regexp.Compile(ov.Pattern)
			if err != nil {
				return nil, fmt.Errorf("override %q pattern compile: %w", ov.Key, err)
			}
			if !re.MatchString(s) {
				return nil, fmt.Errorf("override %q value %q does not match pattern %s", ov.Key, s, ov.Pattern)
			}
		}
	}
	return v, nil
}

// jsonNumber is a JSON number as the caller wrote it. The handler keeps the
// text, so overrideDecimal reads it exactly, as it reads a string.
type jsonNumber string

// decimalChoiceLimits bound a decimal choice as a price amount is bounded.
// CheckDecimal decides them from the digits and the exponent, before any
// arithmetic: a value such as 1e-50000000 would otherwise take seconds to
// compare.
var decimalChoiceLimits = domain.DecimalLimits{IntDigits: 18, Scale: 12}

// overrideDecimal reads a decimal choice: a JSON number or a string holding
// one, exactly. A Go float is refused, because it may not hold the number
// the caller wrote.
func overrideDecimal(key string, v any) (decimal.Decimal, error) {
	var text string
	switch x := v.(type) {
	case jsonNumber:
		text = string(x)
	case string:
		text = x
	default:
		return decimal.Decimal{}, fmt.Errorf("override %q must be a number, such as 30 or \"12.5\", got %s", key, kindOf(v))
	}
	d, err := domain.ParseDecimalString(key, text)
	if err == nil {
		d, err = domain.CheckDecimal(key, d, decimalChoiceLimits)
	}
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("override %q: %w", key, err)
	}
	return d, nil
}

// kindOf names a decoded JSON value's kind for an error message.
func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case jsonNumber:
		return "a number"
	case bool:
		return "true or false"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// templateRefPattern matches `{{ .X }}` references. Recipe load uses it to
// check that every template variable names a declared override key. It is
// a loose matcher that allows whitespace and the dotted form.
var templateRefPattern = regexp.MustCompile(`\{\{\s*\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

// validateTemplateReferences scans every template-bearing field in r, and
// checks that each `{{ .X }}` reference matches a declared override key. It
// catches typos at boot, not at the first install.
func validateTemplateReferences(r domain.Recipe, allowed map[string]struct{}) error {
	check := func(s, where string) error {
		for _, m := range templateRefPattern.FindAllStringSubmatch(s, -1) {
			if _, ok := allowed[m[1]]; !ok {
				return fmt.Errorf("recipe %q: %s references undeclared override %q", r.Key, where, m[1])
			}
		}
		return nil
	}
	if err := check(r.Name, "name"); err != nil {
		return err
	}
	if err := check(r.Summary, "summary"); err != nil {
		return err
	}
	if err := check(r.Description, "description"); err != nil {
		return err
	}
	for i, p := range r.Plans {
		if err := check(p.Code, fmt.Sprintf("plans[%d].code", i)); err != nil {
			return err
		}
		if err := check(p.Name, fmt.Sprintf("plans[%d].name", i)); err != nil {
			return err
		}
		if err := check(p.Currency, fmt.Sprintf("plans[%d].currency", i)); err != nil {
			return err
		}
	}
	return nil
}
