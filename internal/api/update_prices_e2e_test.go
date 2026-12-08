package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/recipe"
)

// An install saves the list's provider costs and leaves a typed one alone.
// POST /v1/plans/{id}/update-prices/preview then lists what updating the
// plan from its list would change, and what it leaves alone, and writes
// nothing.
func TestUpdatePricesPreview(t *testing.T) {
	r := newLagRigBare(t, 0)
	at := lagP0.Add(time.Hour)
	registry, err := recipe.Load()
	if err != nil {
		t.Fatal(err)
	}
	list, _ := registry.Get("ai_models")
	anthropicPrices, openaiPrices := 0, 0
	for _, p := range list.Plans[0].Prices {
		if p.Provider == "anthropic" {
			anthropicPrices++
		} else {
			openaiPrices++
		}
	}

	// A cost typed before the install is left alone by it.
	r.must(http.MethodPut, "/v1/provider-costs", at, map[string]any{
		"provider": "anthropic", "model": "claude-opus-4.5", "token_type": "output", "unit_cost_cents": "0.002",
	}, http.StatusOK)
	inst := r.must(http.MethodPost, "/v1/recipes/ai_models/instantiate", at, map[string]any{"providers": []string{"anthropic"}}, http.StatusCreated)
	planID := flowObj(inst, "created_objects")["plan_ids"].([]any)[0].(string)

	// One cost per Anthropic model and token type, at the list's rate: all
	// but Haiku 5.5's five prices over 100,000 tokens and the typed cost.
	saved := anthropicPrices - 5 - 1
	if n := flowCount(t, r.db, `SELECT count(*) FROM provider_cost_rates WHERE tenant_id = $1 AND unit_cost_cents = list_unit_cost_cents`, r.tenantID); n != saved {
		t.Errorf("costs saved by the install: %d, want %d", n, saved)
	}
	for _, c := range []struct{ model, tokenType, rate, written string }{
		{"claude-opus-4.5", "input", "0.0005", "0.0005"},
		{"claude-haiku-5.5", "input", "0.00001", "0.00001"},
		{"claude-opus-4.5", "output", "0.002", ""},
	} {
		if n := flowCount(t, r.db, `SELECT count(*) FROM provider_cost_rates WHERE tenant_id = $1 AND provider = 'anthropic'
			AND model = $2 AND token_type = $3 AND unit_cost_cents = $4::numeric AND list_unit_cost_cents IS NOT DISTINCT FROM NULLIF($5, '')::numeric`,
			r.tenantID, c.model, c.tokenType, c.rate, c.written); n != 1 {
			t.Errorf("cost %s %s: want %s, written by the list %q", c.model, c.tokenType, c.rate, c.written)
		}
	}
	if n := flowCount(t, r.db, `SELECT jsonb_array_length(metadata->'provider_cost_ids') FROM audit_log WHERE tenant_id = $1 AND resource_type = 'recipe'`, r.tenantID); n != saved {
		t.Errorf("the install's audit row lists %d costs, want %d", n, saved)
	}

	path := "/v1/plans/" + planID + "/update-prices/preview"
	preview := func(body any) recipe.UpdatePreview {
		t.Helper()
		code, raw := r.do(http.MethodPost, path, at, body)
		if code != http.StatusOK {
			t.Fatalf("preview %v: %d %s", body, code, raw)
		}
		var p recipe.UpdatePreview
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	kinds := func(lines []recipe.PriceLine) map[string]int {
		out := map[string]int{}
		for _, l := range lines {
			out[l.Kind]++
		}
		return out
	}
	writes := func() int {
		return flowCount(t, r.db, `SELECT (SELECT count(*) FROM audit_log WHERE tenant_id = $1)
			+ (SELECT count(*) FROM plan_price_versions v JOIN plan_prices p ON p.id = v.price_id WHERE p.tenant_id = $1)
			+ (SELECT count(*) FROM provider_cost_rates WHERE tenant_id = $1)`, r.tenantID)
	}

	// Right after the install only the typed cost differs from the list.
	before := writes()
	fresh := preview(nil)
	if fresh.From != fresh.To || fresh.To != (recipe.ListVersion{Key: "ai_models", Version: list.Version}) || fresh.Effective != "now" ||
		len(fresh.Prices.Changes)+len(fresh.Prices.LeftAlone)+len(fresh.Costs.Changes) != 0 {
		t.Errorf("preview after the install: %+v, want ai_models %s on both sides, now, and no price or cost change", fresh, list.Version)
	}
	if c := fresh.Costs.LeftAlone; len(c) != 1 || c[0].Kind != "set_by_hand" || c[0].Model != "claude-opus-4.5" || !c[0].ListUnitCostCents.Equal(decimal.RequireFromString("0.0025")) {
		t.Errorf("costs left alone = %+v, want the typed opus-4.5 output cost beside the list's 0.0025", c)
	}
	if again := preview(map[string]any{}); again.Fingerprint != fresh.Fingerprint {
		t.Errorf("fingerprint %s, then %s with nothing changed", fresh.Fingerprint, again.Fingerprint)
	}
	if n := writes(); n != before {
		t.Errorf("rows after two previews: %d, want %d: a preview writes nothing", n, before)
	}

	// A person edits one price, removes another, and changes a cost the
	// list wrote.
	price := map[string]string{}
	for _, p := range flowList(r.must(http.MethodGet, "/v1/plans/"+planID, at, nil, http.StatusOK), "prices") {
		m := flowObj(p, "dimension_match")
		if m["model"] == "claude-opus-4.5" {
			price[m["token_type"].(string)] = p["id"].(string)
		}
	}
	r.must(http.MethodPatch, "/v1/plans/"+planID+"/prices/"+price["input"], at, map[string]any{"unit_amount_cents": "0.0006"}, http.StatusOK)
	r.must(http.MethodDelete, "/v1/plans/"+planID+"/prices/"+price["cache_read"], at, nil, http.StatusOK)
	r.must(http.MethodPut, "/v1/provider-costs", at, map[string]any{
		"provider": "anthropic", "model": "claude-opus-4.5", "token_type": "input", "unit_cost_cents": "0.0004",
	}, http.StatusOK)
	before = writes()

	// At a markup of 30 every other price takes the list's rate × 1.3; the
	// edited and the removed one are left alone.
	marked := preview(map[string]any{"markup_percent": "30"})
	if got, want := kinds(marked.Prices.Changes), map[string]int{"rate": anthropicPrices - 2}; !maps.Equal(got, want) {
		t.Errorf("changes at 30%% = %v, want %v", got, want)
	}
	if got, want := kinds(marked.Prices.LeftAlone), map[string]int{"edited": 1, "removed": 1}; !maps.Equal(got, want) {
		t.Errorf("left alone at 30%% = %v, want %v", got, want)
	}
	for _, l := range append(marked.Prices.Changes, marked.Prices.LeftAlone...) {
		if l.PriceID == price["output"] && !l.ListUnitAmountCents.Equal(decimal.RequireFromString("0.00325")) {
			t.Errorf("opus-4.5 output at 30%%: %v, want 0.0025 × 1.3 = 0.00325", l.ListUnitAmountCents)
		}
		if l.PriceID == price["input"] && (l.Kind != "edited" || !l.UnitAmountCents.Equal(decimal.RequireFromString("0.0006"))) {
			t.Errorf("edited opus-4.5 input: %+v, want edited at 0.0006", l)
		}
	}
	if got := costKinds(marked.Costs.LeftAlone); !slices.Equal(got, []string{"edited claude-opus-4.5 input", "set_by_hand claude-opus-4.5 output"}) {
		t.Errorf("costs left alone = %v, want the edited input and the typed output, in the list's order", got)
	}
	if marked.Fingerprint == fresh.Fingerprint {
		t.Error("the fingerprint did not change with the prices and the markup")
	}

	// Taking OpenAI too adds its prices and costs.
	both := preview(map[string]any{"providers": []string{"anthropic", "openai"}, "markup_percent": 0})
	if got, want := kinds(both.Prices.Changes), map[string]int{"add": openaiPrices}; !maps.Equal(got, want) {
		t.Errorf("changes with OpenAI = %v, want %v", got, want)
	}
	if len(both.Costs.Changes) != openaiPrices || !slices.Equal(both.Providers, []string{"anthropic", "openai"}) {
		t.Errorf("%d cost changes for providers %v, want %d adds for both", len(both.Costs.Changes), both.Providers, openaiPrices)
	}

	// A plan anthropic_style made names that list in its record (the 00288
	// backfill); the preview says it comes from there.
	r.exec(`UPDATE recipe_plans SET recipe_key = 'anthropic_style', recipe_version = '11.0.0' WHERE plan_id = $1`, planID)
	old := preview(nil)
	if old.From != (recipe.ListVersion{Key: "anthropic_style", Version: "11.0.0"}) || old.To.Key != "ai_models" {
		t.Errorf("an old plan's preview goes from %+v to %+v, want anthropic_style 11.0.0 to ai_models", old.From, old.To)
	}
	if n := writes(); n != before {
		t.Errorf("rows after the previews: %d, want %d: a preview writes nothing", n, before)
	}

	// With a customer on the plan, a change counts from their next period.
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", at, map[string]any{"plan_id": planID}, http.StatusOK)
	if used := preview(nil); used.Effective != "next_period" {
		t.Errorf("effective on a used plan = %q, want next_period", used.Effective)
	}
	before = writes()

	for _, c := range []struct {
		name, path string
		body       any
		status     int
		code       string
	}{
		{"unknown plan", "/v1/plans/hc_pln_missing/update-prices/preview", nil, http.StatusNotFound, "not_found"},
		{"a plan no list made", "/v1/plans/" + r.planA + "/update-prices/preview", nil, http.StatusConflict, recipe.CodePlanNotFromPriceList},
		{"markup over 1000", path, map[string]any{"markup_percent": 1001}, http.StatusUnprocessableEntity, "validation_error"},
		{"markup not a number", path, map[string]any{"markup_percent": true}, http.StatusUnprocessableEntity, "validation_error"},
		{"no provider", path, map[string]any{"providers": []string{}}, http.StatusUnprocessableEntity, "validation_error"},
		{"another provider", path, map[string]any{"providers": []string{"bedrock"}}, http.StatusUnprocessableEntity, "validation_error"},
		{"an unknown field", path, map[string]any{"markup": 30}, http.StatusUnprocessableEntity, "validation_error"},
	} {
		code, raw := r.do(http.MethodPost, c.path, at, c.body)
		var env struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		if code != c.status || env.Error.Code != c.code {
			t.Errorf("%s: %d %s, want %d %s", c.name, code, raw, c.status, c.code)
		}
	}
	if n := writes(); n != before {
		t.Errorf("rows after the refusals: %d, want %d", n, before)
	}
}

func costKinds(lines []recipe.CostLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.Kind+" "+l.Model+" "+l.TokenType)
	}
	return out
}
