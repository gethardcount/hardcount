package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/pricelist"
)

// A plan made from the list saves the list's provider costs, records one typed at the
// list's rate as the list's, and leaves another typed one alone.
// POST /v1/plans/{id}/update-prices/preview then lists what updating the
// plan from its list would change, and what it leaves alone, and writes
// nothing.
func TestUpdatePricesPreview(t *testing.T) {
	r := newLagRigBare(t, 0)
	at := lagP0.Add(time.Hour)
	registry, err := pricelist.Load()
	if err != nil {
		t.Fatal(err)
	}
	list, _ := registry.Get("ai_models")
	anthropicPrices, openaiPrices, openaiCosts := 0, 0, 0
	for _, p := range list.Prices {
		if p.Provider == "anthropic" {
			anthropicPrices++
			continue
		}
		openaiPrices++
		// A price for prompts over 272,000 tokens stands for no cost.
		if p.DimensionMatch["context_tier"] != "prompt_over_272k" {
			openaiCosts++
		}
	}

	// Two costs typed before the plan is made: one at the list's rate, which the
	// create records as the list's, and one it leaves alone.
	for tokenType, rate := range map[string]string{"input": "0.0005", "output": "0.002"} {
		r.must(http.MethodPut, "/v1/provider-costs", at, map[string]any{
			"provider": "anthropic", "model": "claude-opus-4.5", "token_type": tokenType, "unit_cost_cents": rate,
		}, http.StatusOK)
	}
	planID := r.must(http.MethodPost, "/v1/price-lists/ai_models/plans", at, map[string]any{"name": "AI API", "code": "ai_api_pro", "providers": []string{"anthropic"}}, http.StatusCreated)["id"].(string)

	// One cost per Anthropic model and token type, at the list's rate: all
	// but Haiku 5.5's five prices over 100,000 tokens and the typed cost.
	saved := anthropicPrices - 5 - 1
	if n := flowCount(t, r.db, `SELECT count(*) FROM provider_cost_rates WHERE tenant_id = $1 AND unit_cost_cents = list_unit_cost_cents`, r.tenantID); n != saved {
		t.Errorf("costs saved with the plan: %d, want %d", n, saved)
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
	if n := flowCount(t, r.db, `SELECT jsonb_array_length(metadata->'provider_cost_ids') FROM audit_log WHERE tenant_id = $1 AND resource_type = 'plan' AND action = 'create' AND resource_id = $2`, r.tenantID, planID); n != saved {
		t.Errorf("the plan's audit row lists %d costs saved, want %d, the typed opus-4.5 input included", n, saved)
	}

	path := "/v1/plans/" + planID + "/update-prices/preview"
	preview := func(body any) pricelist.UpdatePreview {
		t.Helper()
		code, raw := r.do(http.MethodPost, path, at, body)
		if code != http.StatusOK {
			t.Fatalf("preview %v: %d %s", body, code, raw)
		}
		var p pricelist.UpdatePreview
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	kinds := func(lines []pricelist.PriceLine) map[string]int {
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

	// Right after the create only the typed cost differs from the list.
	before := writes()
	fresh := preview(nil)
	if !fresh.UpToDate || fresh.From != fresh.To || fresh.To != (pricelist.ListVersion{Key: "ai_models", Version: list.Version}) || fresh.Effective != "now" ||
		len(fresh.Prices.Changes)+len(fresh.Prices.LeftAlone)+len(fresh.Costs.Changes) != 0 {
		t.Errorf("preview after the create: %+v, want up to date: ai_models %s on both sides, now, and no price or cost change", fresh, list.Version)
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
	if len(both.Costs.Changes) != openaiCosts || !slices.Equal(both.Providers, []string{"anthropic", "openai"}) {
		t.Errorf("%d cost changes for providers %v, want %d adds for both", len(both.Costs.Changes), both.Providers, openaiCosts)
	}

	// A plan an old release made from the list anthropic_style has that
	// list's version in its record (migration 00324); the preview says so.
	r.exec(`UPDATE plan_price_lists SET list_version = '11.0.0' WHERE plan_id = $1`, planID)
	old := preview(nil)
	if old.From != (pricelist.ListVersion{Key: "ai_models", Version: "11.0.0"}) || old.To != fresh.To || old.UpToDate {
		t.Errorf("an old plan's preview goes from %+v to %+v, up to date %v; want 11.0.0 to %+v, not up to date", old.From, old.To, old.UpToDate, fresh.To)
	}
	if n := writes(); n != before {
		t.Errorf("rows after the previews: %d, want %d: a preview writes nothing", n, before)
	}

	// With a customer on the plan, a change counts from their next period.
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", at, map[string]any{"plan_id": planID}, http.StatusOK)
	used := preview(nil)
	if used.Effective != "next_period" {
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
		{"a plan no list made", "/v1/plans/" + r.planA + "/update-prices/preview", nil, http.StatusConflict, pricelist.CodePlanNotFromPriceList},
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

	// Applied from now, the update on the used plan answers from_now.
	applied := r.must(http.MethodPost, "/v1/plans/"+planID+"/update-prices", at, map[string]any{"fingerprint": used.Fingerprint, "effective": "from_now"}, http.StatusOK)
	if flowStr(applied, "effective") != "from_now" {
		t.Errorf("an update applied from now on a used plan: effective %q, want from_now", flowStr(applied, "effective"))
	}
}

func costKinds(lines []pricelist.CostLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.Kind+" "+l.Model+" "+l.TokenType)
	}
	return out
}

// POST /v1/plans/{id}/update-prices makes the update a preview listed,
// with the preview's fingerprint: each listed price takes the list's rate
// and gets its audit row, a cost the list wrote at an older rate takes the
// new one with a row of its own, a price typed at the list's rate is
// recorded as the list's, and the plan gets one row naming the prices. A stale or
// missing fingerprint writes nothing, and so does an update of an
// up-to-date plan.
func TestUpdatePrices(t *testing.T) {
	r := newLagRigBare(t, 0)
	at := lagP0.Add(time.Hour)
	planID := r.must(http.MethodPost, "/v1/price-lists/ai_models/plans", at, map[string]any{"name": "AI API", "code": "ai_api_pro", "providers": []string{"anthropic"}}, http.StatusCreated)["id"].(string)
	rates := func() map[string]string {
		out := map[string]string{}
		for _, p := range flowList(r.must(http.MethodGet, "/v1/plans/"+planID, at, nil, http.StatusOK), "prices") {
			out[p["id"].(string)] = p["unit_amount_cents"].(string)
		}
		return out
	}
	opus := map[string]string{}
	for _, p := range flowList(r.must(http.MethodGet, "/v1/plans/"+planID, at, nil, http.StatusOK), "prices") {
		if m := flowObj(p, "dimension_match"); m["model"] == "claude-opus-4.5" {
			opus[m["token_type"].(string)] = p["id"].(string)
		}
	}

	// A person edits one price and types another at the list's rate at a
	// markup of 30 (0.0025 × 1.3). The list wrote one cost at an older rate.
	r.must(http.MethodPatch, "/v1/plans/"+planID+"/prices/"+opus["input"], at, map[string]any{"unit_amount_cents": "0.0006"}, http.StatusOK)
	r.must(http.MethodPatch, "/v1/plans/"+planID+"/prices/"+opus["output"], at, map[string]any{"unit_amount_cents": "0.00325"}, http.StatusOK)
	// Raw SQL: a plan made from an older list leaves this cost; no route can.
	r.exec(`UPDATE provider_cost_rates SET unit_cost_cents = 0.0001, list_unit_cost_cents = 0.0001
		WHERE tenant_id = $1 AND model = 'claude-opus-4.5' AND token_type = 'cache_read'`, r.tenantID)

	code, raw := r.do(http.MethodPost, "/v1/plans/"+planID+"/update-prices/preview", at, map[string]any{"markup_percent": 30})
	if code != http.StatusOK {
		t.Fatalf("preview: %d %s", code, raw)
	}
	var p pricelist.UpdatePreview
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	for _, l := range append(p.Prices.Changes, p.Prices.LeftAlone...) {
		if l.PriceID == opus["output"] {
			t.Errorf("the opus-4.5 output price, typed at the list's rate, has a line: %+v", l)
		}
	}
	if !slices.Equal(costKinds(p.Costs.Changes), []string{"rate claude-opus-4.5 cache_read"}) {
		t.Fatalf("cost changes %v, want the opus-4.5 cache_read cost", costKinds(p.Costs.Changes))
	}

	path := "/v1/plans/" + planID + "/update-prices"
	writes := func() int {
		return flowCount(t, r.db, `SELECT (SELECT count(*) FROM audit_log WHERE tenant_id = $1)
			+ (SELECT count(*) FROM plan_price_versions v JOIN plan_prices p ON p.id = v.price_id WHERE p.tenant_id = $1)
			+ (SELECT count(*) FROM provider_cost_rates WHERE tenant_id = $1 AND unit_cost_cents = 0.0001)`, r.tenantID)
	}
	before, ratesBefore := writes(), rates()
	for _, c := range []struct {
		name        string
		body        any
		status      int
		code, param string
	}{
		{"no fingerprint", map[string]any{"markup_percent": 30}, http.StatusUnprocessableEntity, "validation_error", "fingerprint"},
		{"no body", nil, http.StatusBadRequest, "invalid_request", ""},
		{"the preview's fingerprint at another markup", map[string]any{"fingerprint": p.Fingerprint}, http.StatusConflict, pricelist.CodePriceListChanged, ""},
	} {
		code, raw := r.do(http.MethodPost, path, at, c.body)
		var env struct {
			Error struct{ Code, Param string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		if code != c.status || env.Error.Code != c.code || env.Error.Param != c.param {
			t.Errorf("%s: %d %s, want %d %s", c.name, code, raw, c.status, c.code)
		}
	}
	if n := writes(); n != before {
		t.Fatalf("rows after the refusals: %d, want %d", n, before)
	}

	r.must(http.MethodPost, path, at, map[string]any{"markup_percent": 30, "fingerprint": p.Fingerprint}, http.StatusOK)
	after := rates()
	listed := map[string]string{}
	for _, l := range p.Prices.Changes {
		listed[l.PriceID] = l.ListUnitAmountCents.String()
	}
	for id, rate := range after {
		if want, ok := listed[id]; ok && rate != want {
			t.Errorf("price %s = %s, want the list's %s", id, rate, want)
		} else if !ok && rate != ratesBefore[id] {
			t.Errorf("price %s = %s, not listed, want it as it was, %s", id, rate, ratesBefore[id])
		}
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND resource_type = 'plan_price' AND metadata->>'effective' = 'now'`, r.tenantID); n != len(p.Prices.Changes)+2 {
		t.Errorf("price audit rows %d, want the two hand edits and %d from the update", n, len(p.Prices.Changes))
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND resource_type = 'provider_cost'
		AND metadata->>'model' = 'claude-opus-4.5' AND metadata->>'token_type' = 'cache_read' AND metadata->>'before_unit_cost_cents' = '0.0001'`, r.tenantID); n != 1 {
		t.Errorf("rewritten cost's audit rows %d, want 1 with the rate before", n)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND resource_type = 'plan' AND resource_id = $2
		AND jsonb_array_length(metadata->'price_ids') = $3
		AND metadata->>'markup_percent' = '30'`, r.tenantID, planID, len(p.Prices.Changes)); n != 1 {
		t.Errorf("the plan's update rows %d, want 1 naming %d prices written", n, len(p.Prices.Changes))
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM plan_price_lists WHERE plan_id = $1 AND written_rates->>$2 = '0.00325'`, planID, opus["output"]); n != 1 {
		t.Error("the opus-4.5 output price typed at the list's rate is not recorded as the list's")
	}

	// The plan now takes a markup of 30 and is up to date; an update writes
	// nothing.
	code, raw = r.do(http.MethodPost, "/v1/plans/"+planID+"/update-prices/preview", at, nil)
	var now pricelist.UpdatePreview
	if err := json.Unmarshal(raw, &now); code != http.StatusOK || err != nil || !now.UpToDate || now.MarkupPercent.String() != "30" {
		t.Fatalf("preview after the update: %d %s, want up to date at 30", code, raw)
	}
	before = writes()
	r.must(http.MethodPost, path, at, map[string]any{"fingerprint": now.Fingerprint}, http.StatusOK)
	if n := writes(); n != before {
		t.Errorf("rows after updating an up-to-date plan: %d, want %d", n, before)
	}

	// The edited price typed back to the list's rate has no line, but the
	// plan is not up to date until an update records it.
	r.must(http.MethodPatch, "/v1/plans/"+planID+"/prices/"+opus["input"], at, map[string]any{"unit_amount_cents": "0.00065"}, http.StatusOK)
	for _, upToDate := range []bool{false, true} {
		code, raw = r.do(http.MethodPost, "/v1/plans/"+planID+"/update-prices/preview", at, nil)
		var typed pricelist.UpdatePreview
		if err := json.Unmarshal(raw, &typed); code != http.StatusOK || err != nil {
			t.Fatalf("preview of the typed price: %d %s", code, raw)
		}
		if n := len(typed.Prices.Changes) + len(typed.Prices.LeftAlone) + len(typed.Costs.Changes); typed.UpToDate != upToDate || n != 0 {
			t.Errorf("preview of the typed price: up to date %v with %d lines, want %v and none", typed.UpToDate, n, upToDate)
		}
		if !upToDate {
			r.must(http.MethodPost, path, at, map[string]any{"fingerprint": typed.Fingerprint}, http.StatusOK)
		}
	}
}
