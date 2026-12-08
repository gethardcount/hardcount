package recipe

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A second plan from the installed list, at another markup and with a
// provider the first did not take, made the plan new customers get: every
// price is exactly the list's rate times that markup, its preview right
// after is up to date, the new provider's costs are saved, and the first
// plan and the install record are untouched. One audit row names the plan.
func TestCreatePlan_AtAnotherMarkup(t *testing.T) {
	f := newRecipeFixture(t)
	logger := audit.NewLogger(f.db)
	f.svc.SetAuditLogger(logger)
	tenantID := testutil.CreateTestTenant(t, f.db, "another plan")
	ctx := postgres.WithLivemode(context.Background(), false)
	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", map[string]any{"markup_percent": jsonNumber("30")}, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	first := inst.CreatedObjects.PlanIDs[0]
	firstRates, _ := planRates(t, f, ctx, tenantID, first)
	firstList, err := f.pricingSvc.PlanPriceList(ctx, tenantID, first)
	if err != nil {
		t.Fatal(err)
	}

	got, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", map[string]any{
		"plan_name": "AI API (Bob)", "plan_code": "ai_api_bob", "markup_percent": jsonNumber("20"),
	}, PlanOptions{DefaultForNewCustomers: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != "ai_api_bob" || got.Name != "AI API (Bob)" || got.Used || !got.DefaultForNewCustomers {
		t.Errorf("plan = %+v, want ai_api_bob \"AI API (Bob)\", unused, the default", got.Plan)
	}

	list, _ := f.svc.registry.Get("ai_models")
	want := map[string]decimal.Decimal{}
	for _, p := range list.Plans[0].Prices {
		want[labelText(p.DimensionMatch)] = p.UnitAmountCents.Mul(decimal.RequireFromString("1.2"))
	}
	prices, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prices) != len(want) || len(got.Prices) != len(want) {
		t.Errorf("prices: %d stored, %d answered, want the list's %d", len(prices), len(got.Prices), len(want))
	}
	for _, p := range prices {
		if w, ok := want[labelText(p.DimensionMatch)]; !ok || !p.UnitAmountCents.Equal(w) {
			t.Errorf("price %s = %s, want %s", labelText(p.DimensionMatch), p.UnitAmountCents, w)
		}
	}

	stored, err := f.pricingSvc.PlanPriceList(ctx, tenantID, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.Key != "ai_models" || !stored.MarkupPercent.Equal(decimal.NewFromInt(20)) || !slices.Equal(stored.Providers, []string{"anthropic", "openai"}) {
		t.Errorf("stored price list = %+v, want ai_models at 20%%, anthropic and openai", stored)
	}
	if a := got.PriceList; a == nil || a.Version != stored.Version || !a.MarkupPercent.Equal(stored.MarkupPercent) || !slices.Equal(a.Providers, stored.Providers) {
		t.Errorf("answered price list = %+v, want the stored %+v", a, stored)
	}
	preview, err := f.svc.PreviewUpdate(ctx, tenantID, got.ID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.UpToDate {
		t.Errorf("preview right after: not up to date: %+v", preview)
	}

	costs := costRates(t, f, ctx, tenantID)
	for _, p := range list.Plans[0].Prices {
		if p.Provider != "openai" || len(p.DimensionMatch) != 2 {
			continue
		}
		k := tokenKey{p.DimensionMatch["model"], p.DimensionMatch["token_type"]}
		if r := p.UnitAmountCents.String(); costs[k] != r+" "+r {
			t.Errorf("cost %v = %q, want the list's %s", k, costs[k], r)
		}
	}

	after, _ := planRates(t, f, ctx, tenantID, first)
	afterList, err := f.pricingSvc.PlanPriceList(ctx, tenantID, first)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(firstRates, after) || !afterList.MarkupPercent.Equal(firstList.MarkupPercent) || !slices.Equal(afterList.Providers, firstList.Providers) {
		t.Errorf("the first plan changed: %+v, was %+v", afterList, firstList)
	}
	if n := countRows(t, f.db, tenantID, "recipe_instances"); n != 1 {
		t.Errorf("install records = %d, want the one install", n)
	}
	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{ResourceType: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ResourceID != got.ID || rows[0].Metadata["markup_percent"] != "20" ||
		rows[0].Metadata["default_for_new_customers"] != true || rows[0].Metadata["meter_ids"] == nil {
		t.Errorf("plan audit rows = %+v, want one for %s at 20, the default, with its meter", rows, got.ID)
	}
}

// Nothing reads the install record, so a plan can be made from a list the
// account never installed. The list's meter and costs come with it.
func TestCreatePlan_NeedsNoInstall(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "plan with no install")
	ctx := postgres.WithLivemode(context.Background(), false)
	got, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", nil, PlanOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != "ai_api_pro" || countRows(t, f.db, tenantID, "recipe_instances") != 0 {
		t.Errorf("plan %q, want ai_api_pro and no install record", got.Code)
	}
	if countRows(t, f.db, tenantID, "meters") != 1 || countRows(t, f.db, tenantID, "provider_cost_rates") == 0 {
		t.Error("want the list's meter and its costs")
	}
}

// Each refusal makes nothing: no meter, plan, price, record, cost or audit
// row. A code another plan holds is refused, where an install would take
// a free one.
func TestCreatePlan_RefusesAndMakesNothing(t *testing.T) {
	f := newRecipeFixture(t)
	f.svc.SetAuditLogger(audit.NewLogger(f.db))
	tenantID := testutil.CreateTestTenant(t, f.db, "plan refusals")
	ctx := postgres.WithLivemode(context.Background(), false)
	if _, _, err := f.pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{Code: "ai_api_bob", Name: "Bob", Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		overrides map[string]any
		providers []string
		kind      error
		field     string
	}{
		{"a taken code", map[string]any{"plan_code": "ai_api_bob"}, nil, errs.ErrAlreadyExists, "code"},
		{"a markup over 1000", map[string]any{"plan_code": "ai_api_x", "markup_percent": jsonNumber("1001")}, nil, errs.ErrValidation, "overrides"},
		{"an unknown provider", map[string]any{"plan_code": "ai_api_x"}, []string{"mistral"}, errs.ErrValidation, "providers"},
		{"no provider", map[string]any{"plan_code": "ai_api_x"}, []string{}, errs.ErrValidation, "providers"},
	} {
		_, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", c.overrides, PlanOptions{Providers: c.providers})
		if !errors.Is(err, c.kind) || errs.Field(err) != c.field {
			t.Errorf("%s: err = %v on %q, want %v on %s", c.name, err, errs.Field(err), c.kind, c.field)
		}
	}
	for table, want := range map[string]int{"plans": 1, "meters": 0, "plan_prices": 0, "recipe_plans": 0, "provider_cost_rates": 0, "audit_log": 0} {
		if n := countRows(t, f.db, tenantID, table); n != want {
			t.Errorf("%s: %d rows, want %d", table, n, want)
		}
	}
}
