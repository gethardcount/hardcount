package pricelist

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A second plan from the list, at another markup and with a
// provider the first did not take, made the plan new customers get: every
// price is exactly the list's rate times that markup, its preview right
// after is up to date, the new provider's costs are saved, and the first
// plan is untouched. One audit row names the plan and what came with it.
func TestCreatePlan_AtAnotherMarkup(t *testing.T) {
	f := newIntegrationFixture(t)
	logger := audit.NewLogger(f.db)
	tenantID := testutil.CreateTestTenant(t, f.db, "another plan")
	ctx := postgres.WithLivemode(context.Background(), false)
	thirty, twenty := decimal.NewFromInt(30), decimal.NewFromInt(20)
	firstPlan, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", CreatePlanInput{Name: "AI API", Code: "ai_api_pro", MarkupPercent: &thirty, Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	first := firstPlan.ID
	firstRates, _ := planRates(t, f, ctx, tenantID, first)
	firstList, err := f.pricingSvc.PlanPriceList(ctx, tenantID, first)
	if err != nil {
		t.Fatal(err)
	}

	f.svc.SetAuditLogger(logger) // after the first plan: only the second's row counts
	got, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", CreatePlanInput{
		Name: "AI API (Bob)", Code: "ai_api_bob", MarkupPercent: &twenty, DefaultForNewCustomers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != "ai_api_bob" || got.Name != "AI API (Bob)" || got.Used || !got.DefaultForNewCustomers {
		t.Errorf("plan = %+v, want ai_api_bob \"AI API (Bob)\", unused, the default", got.Plan)
	}

	list, _ := f.svc.registry.Get("ai_models")
	want := map[string]decimal.Decimal{}
	for _, p := range list.Prices {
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
	for _, p := range list.Prices {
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
	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{ResourceType: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ResourceID != got.ID {
		t.Fatalf("plan audit rows = %+v, want one for %s", rows, got.ID)
	}
	meta := rows[0].Metadata
	ids := func(key string) int { l, _ := meta[key].([]any); return len(l) }
	if meta["price_list"] != "ai_models" || meta["price_list_version"] != list.Version || meta["markup_percent"] != "20" || meta["default_for_new_customers"] != true ||
		ids("price_ids") != len(want) || ids("meter_ids") != 1 || ids("provider_cost_ids") != 159 {
		t.Errorf("audit metadata = %v, want ai_models %s at 20, the default, with its prices, its meter and OpenAI's 159 new costs", meta, list.Version)
	}
}

// Each refusal makes nothing: no meter, plan, price, record, cost or audit
// row. The name and code take the checks of POST /v1/plans, and a code
// another plan has is refused.
func TestCreatePlan_RefusesAndMakesNothing(t *testing.T) {
	f := newIntegrationFixture(t)
	f.svc.SetAuditLogger(audit.NewLogger(f.db))
	tenantID := testutil.CreateTestTenant(t, f.db, "plan refusals")
	ctx := postgres.WithLivemode(context.Background(), false)
	if _, _, err := f.pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{Code: "ai_api_bob", Name: "Bob", Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		in    CreatePlanInput
		kind  error
		field string
	}{
		{"a taken code", CreatePlanInput{Name: "A", Code: "ai_api_bob"}, errs.ErrAlreadyExists, "code"},
		{"no code", CreatePlanInput{Name: "A"}, errs.ErrValidation, "code"},
		{"no name", CreatePlanInput{Code: "ai_api_x"}, errs.ErrValidation, "name"},
	} {
		_, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", c.in)
		if !errors.Is(err, c.kind) || errs.Field(err) != c.field {
			t.Errorf("%s: err = %v on %q, want %v on %s", c.name, err, errs.Field(err), c.kind, c.field)
		}
	}
	for table, want := range map[string]int{"plans": 1, "meters": 0, "plan_prices": 0, "plan_price_lists": 0, "provider_cost_rates": 0, "audit_log": 0} {
		if n := countRows(t, f.db, tenantID, table); n != want {
			t.Errorf("%s: %d rows, want %d", table, n, want)
		}
	}
}

// racingPricingWriter runs a second, complete create (race) at the request's
// first meter read, and lets it commit: before the read with beforeRead, or
// after it.
type racingPricingWriter struct {
	PricingWriter
	beforeRead bool
	race       func()
	fired      bool
}

func (r *racingPricingWriter) GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error) {
	if !r.fired && r.beforeRead {
		r.fired = true
		r.race()
	}
	m, err := r.PricingWriter.GetMeterByEventNameTx(ctx, tx, eventName)
	if !r.fired {
		r.fired = true
		r.race()
	}
	return m, err
}

// The same request sent twice at once makes one plan. The second answers
// 409 and leaves only the first's rows: it meets the first's meter when it
// read none, else the first's plan code.
func TestCreatePlan_TwiceAtOnceMakesOnePlan(t *testing.T) {
	for field, beforeRead := range map[string]bool{"code": true, "event_name": false} {
		t.Run(field, func(t *testing.T) {
			f := newIntegrationFixture(t)
			tenantID := testutil.CreateTestTenant(t, f.db, "two creates at once")
			ctx := postgres.WithLivemode(context.Background(), false)
			racing := &racingPricingWriter{PricingWriter: f.pricingSvc, beforeRead: beforeRead, race: func() {
				if _, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", allProviders); err != nil {
					t.Fatalf("the first create: %v", err)
				}
			}}
			_, err := testparts.Fill(NewService(f.db, f.store, f.svc.registry, racing, f.costs)).CreatePlan(ctx, tenantID, "ai_models", allProviders)
			if !errors.Is(err, errs.ErrAlreadyExists) || errs.Field(err) != field {
				t.Fatalf("second create: %v on %q, want already exists on %s", err, errs.Field(err), field)
			}
			for table, want := range map[string]int{"meters": 1, "plans": 1, "plan_prices": 359, "plan_price_lists": 1, "provider_cost_rates": 289} {
				if n := countRows(t, f.db, tenantID, table); n != want {
					t.Errorf("%s: %d rows, want the first create's %d", table, n, want)
				}
			}
		})
	}
}
