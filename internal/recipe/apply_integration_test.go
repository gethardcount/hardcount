package recipe

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// tokenKey names a price or cost of the list by model and token type.
type tokenKey struct{ model, tokenType string }

// olderList is ai_models as an earlier release could have had it: the
// halved rates were half of today's, Claude Sonnet 4.5 had no cache_read
// price, and it priced claude-retired-1, which the list no longer has.
func olderList(cur domain.Recipe, halved []tokenKey) domain.Recipe {
	old := cur
	old.Version = "0.9.0"
	plan := cur.Plans[0]
	plan.Prices = nil
	for _, p := range cur.Plans[0].Prices {
		k := tokenKey{p.DimensionMatch["model"], p.DimensionMatch["token_type"]}
		if p.Provider != "anthropic" || k == (tokenKey{"claude-sonnet-4.5", "cache_read"}) {
			continue
		}
		if slices.Contains(halved, k) {
			p.UnitAmountCents = p.UnitAmountCents.Div(decimal.NewFromInt(2))
		}
		plan.Prices = append(plan.Prices, p)
	}
	plan.Prices = append(plan.Prices, domain.RecipePrice{
		Meter: "tokens", Provider: "anthropic",
		DimensionMatch: map[string]string{"model": "claude-retired-1", "token_type": "input"},
		PriceShape:     domain.PriceShape{UnitAmountCents: decimal.RequireFromString("0.0001")},
	})
	old.Plans = []domain.RecipePlan{plan}
	return old
}

// listRate is the current list's rate for an Anthropic model and token type.
func listRate(t *testing.T, cur domain.Recipe, k tokenKey) decimal.Decimal {
	t.Helper()
	for _, p := range cur.Plans[0].Prices {
		if p.Provider == "anthropic" && len(p.DimensionMatch) == 2 && p.DimensionMatch["model"] == k.model && p.DimensionMatch["token_type"] == k.tokenType {
			return p.UnitAmountCents
		}
	}
	t.Fatalf("the list has no price for %v", k)
	return decimal.Decimal{}
}

// planRates returns the plan's prices from now on: rate by price id, and
// price id by model and token type.
func planRates(t *testing.T, f *recipeIntegrationFixture, ctx context.Context, tenantID, planID string) (map[string]string, map[tokenKey]string) {
	t.Helper()
	prices, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, planID)
	if err != nil {
		t.Fatal(err)
	}
	rates, ids := map[string]string{}, map[tokenKey]string{}
	for _, p := range prices {
		rates[p.ID] = p.UnitAmountCents.String()
		ids[tokenKey{p.DimensionMatch["model"], p.DimensionMatch["token_type"]}] = p.ID
	}
	return rates, ids
}

// costRates returns the account's costs: "rate marker" by model and token
// type, the marker "-" when no list wrote the cost.
func costRates(t *testing.T, f *recipeIntegrationFixture, ctx context.Context, tenantID string) map[tokenKey]string {
	t.Helper()
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	costs, err := f.costs.ProviderCostRatesTx(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[tokenKey]string{}
	for _, c := range costs {
		marker := "-"
		if c.ListUnitCostCents.Valid {
			marker = c.ListUnitCostCents.Decimal.String()
		}
		out[tokenKey{c.Model, c.TokenType}] = c.UnitCostCents.String() + " " + marker
	}
	return out
}

func priceKinds(lines []PriceLine) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l.Kind+" "+l.DimensionMatch["model"]+" "+l.DimensionMatch["token_type"])
	}
	slices.Sort(out)
	return out
}

func costKindsOf(lines []CostLine) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l.Kind+" "+l.Model+" "+l.TokenType)
	}
	slices.Sort(out)
	return out
}

// A plan installed from an older version of the list, then changed by a
// person, is updated to the current list. The preview names every
// difference, the update makes exactly those, and what the person set
// stays: an edited price and a changed cost.
func TestApplyUpdate_FromAnOlderList(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "update from an older list")
	ctx := postgres.WithLivemode(context.Background(), false)
	d := decimal.RequireFromString
	current, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := current.Get("ai_models")
	var (
		opusIn, opusOut       = tokenKey{"claude-opus-4.5", "input"}, tokenKey{"claude-opus-4.5", "output"}
		sonnetIn, sonnetCache = tokenKey{"claude-sonnet-4.5", "input"}, tokenKey{"claude-sonnet-4.5", "cache_read"}
		haikuIn, haikuOut     = tokenKey{"claude-haiku-4.5", "input"}, tokenKey{"claude-haiku-4.5", "output"}
		retired               = tokenKey{"claude-retired-1", "input"}
	)
	old := olderList(cur, []tokenKey{opusIn, opusOut, sonnetIn, haikuIn, haikuOut})
	oldSvc := NewService(f.db, f.store, &Registry{byKey: map[string]domain.Recipe{"ai_models": old}}, f.pricingSvc, f.costs)
	inst, err := oldSvc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatalf("install the older list: %v", err)
	}
	planID := inst.CreatedObjects.PlanIDs[0]
	_, ids := planRates(t, f, ctx, tenantID, planID)

	// The person's changes: an edited price, a price typed to today's
	// listed amount, a changed cost and a cost typed at today's amount.
	for k, rate := range map[tokenKey]decimal.Decimal{opusOut: d("0.0042"), sonnetIn: listRate(t, cur, sonnetIn)} {
		if _, err := f.pricingSvc.EditPrice(ctx, tenantID, planID, ids[k], domain.PriceShape{UnitAmountCents: rate}); err != nil {
			t.Fatal(err)
		}
	}
	for k, rate := range map[tokenKey]decimal.Decimal{haikuIn: d("0.00009"), haikuOut: listRate(t, cur, haikuOut)} {
		if _, err := f.costs.UpsertProviderCostRate(ctx, tenantID, domain.ProviderCostRate{Provider: "anthropic", Model: k.model, TokenType: k.tokenType, UnitCostCents: rate}); err != nil {
			t.Fatal(err)
		}
	}

	svc := NewService(f.db, f.store, current, f.pricingSvc, f.costs)
	p, err := svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"price changes", priceKinds(p.Prices.Changes), []string{"add claude-sonnet-4.5 cache_read", "rate claude-haiku-4.5 input", "rate claude-haiku-4.5 output", "rate claude-opus-4.5 input"}},
		{"prices left alone", priceKinds(p.Prices.LeftAlone), []string{"edited claude-opus-4.5 output", "gone_from_list claude-retired-1 input"}},
		{"prices that follow the list", priceKinds(p.Prices.FollowsList), []string{"follows_list claude-sonnet-4.5 input"}},
		{"cost changes", costKindsOf(p.Costs.Changes), []string{"add claude-sonnet-4.5 cache_read", "rate claude-opus-4.5 input", "rate claude-opus-4.5 output", "rate claude-sonnet-4.5 input"}},
		{"costs left alone", costKindsOf(p.Costs.LeftAlone), []string{"edited claude-haiku-4.5 input"}},
		{"costs that follow the list", costKindsOf(p.Costs.FollowsList), []string{"follows_list claude-haiku-4.5 output"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if p.From.Version != "0.9.0" || p.To.Version != cur.Version || p.UpToDate {
		t.Errorf("preview from %v to %v, up to date %v; want 0.9.0 to %s, not up to date", p.From, p.To, p.UpToDate, cur.Version)
	}

	pricesBefore, _ := planRates(t, f, ctx, tenantID, planID)
	costsBefore := costRates(t, f, ctx, tenantID)
	applied, err := svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, p.Fingerprint)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Fingerprint != p.Fingerprint {
		t.Errorf("the update made %s, want the preview %s", applied.Fingerprint, p.Fingerprint)
	}

	// Exactly the listed prices changed, each to the list's rate.
	pricesAfter, idsAfter := planRates(t, f, ctx, tenantID, planID)
	var changed []tokenKey
	for k, id := range idsAfter {
		if pricesBefore[id] != pricesAfter[id] {
			changed = append(changed, k)
			if want := listRate(t, cur, k).String(); pricesAfter[id] != want {
				t.Errorf("price %v = %s after the update, want the list's %s", k, pricesAfter[id], want)
			}
		}
	}
	if !sameKeys(changed, []tokenKey{opusIn, haikuIn, haikuOut, sonnetCache}) {
		t.Errorf("prices the update changed = %v, want opus-4.5 input, haiku-4.5 input and output, and the new sonnet-4.5 cache_read", changed)
	}
	if pricesAfter[idsAfter[opusOut]] != "0.0042" || pricesAfter[idsAfter[retired]] != "0.0001" {
		t.Errorf("edited price %s, retired model's %s; want both as they were", pricesAfter[idsAfter[opusOut]], pricesAfter[idsAfter[retired]])
	}

	// Exactly the listed costs changed; the person's cost stayed, and the
	// cost at today's amount is now recorded as the list's.
	costsAfter := costRates(t, f, ctx, tenantID)
	changed = nil
	for k, v := range costsAfter {
		if costsBefore[k] != v {
			changed = append(changed, k)
		}
	}
	if !sameKeys(changed, []tokenKey{opusIn, opusOut, sonnetIn, sonnetCache, haikuOut}) {
		t.Errorf("costs the update changed = %v, want opus-4.5 input and output, sonnet-4.5 input and cache_read, and haiku-4.5 output's marker", changed)
	}
	// The marker still holds the older list's rate, so the cost stays the
	// person's.
	if got, want := costsAfter[haikuIn], "0.00009 "+listRate(t, cur, haikuIn).Div(decimal.NewFromInt(2)).String(); got != want {
		t.Errorf("the person's haiku-4.5 input cost = %q, want %q", got, want)
	}
	if r := listRate(t, cur, haikuOut).String(); costsAfter[haikuOut] != r+" "+r {
		t.Errorf("haiku-4.5 output cost = %q, want the list's %s, recorded as the list's", costsAfter[haikuOut], r)
	}

	// Now the plan is up to date, and what the person set is still left
	// alone.
	again, err := svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !again.UpToDate || again.From != again.To ||
		!slices.Equal(priceKinds(again.Prices.LeftAlone), []string{"edited claude-opus-4.5 output", "gone_from_list claude-retired-1 input"}) ||
		!slices.Equal(costKindsOf(again.Costs.LeftAlone), []string{"edited claude-haiku-4.5 input"}) {
		t.Errorf("preview after the update = %+v, want up to date with the edited price, the retired model and the changed cost left alone", again)
	}
}

func sameKeys(got, want []tokenKey) bool {
	g := map[tokenKey]bool{}
	for _, k := range got {
		g[k] = true
	}
	w := map[tokenKey]bool{}
	for _, k := range want {
		w[k] = true
	}
	return len(got) == len(want) && maps.Equal(g, w)
}

// An update whose preview no longer holds writes nothing and answers
// price_list_changed: a price a person edited after the preview, or a cost
// a person saved after the update read the costs, which the cost store's
// guard keeps.
func TestApplyUpdate_RefusesWhenThePreviewMoved(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "update refused")
	ctx := postgres.WithLivemode(context.Background(), false)
	d := decimal.RequireFromString
	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	planID := inst.CreatedObjects.PlanIDs[0]
	_, ids := planRates(t, f, ctx, tenantID, planID)
	thirty := d("30")
	opts := UpdateOptions{MarkupPercent: &thirty}

	p, err := f.svc.PreviewUpdate(ctx, tenantID, planID, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pricingSvc.EditPrice(ctx, tenantID, planID, ids[tokenKey{"claude-opus-4.5", "input"}], domain.PriceShape{UnitAmountCents: d("0.0006")}); err != nil {
		t.Fatal(err)
	}
	before, _ := planRates(t, f, ctx, tenantID, planID)
	if _, err := f.svc.ApplyUpdate(ctx, tenantID, planID, opts, p.Fingerprint); errs.Code(err) != CodePriceListChanged {
		t.Fatalf("update after a price edit: %v, want %s", err, CodePriceListChanged)
	}
	if after, _ := planRates(t, f, ctx, tenantID, planID); !maps.Equal(after, before) {
		t.Error("a refused update changed a price")
	}

	// A cost the list wrote at an older rate, so the update would rewrite
	// it. A person saves it after the update read the costs.
	opusOut := tokenKey{"claude-opus-4.5", "output"}
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE provider_cost_rates SET unit_cost_cents = 0.0001, list_unit_cost_cents = 0.0001 WHERE model = $1 AND token_type = $2`, opusOut.model, opusOut.tokenType); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p, err = f.svc.PreviewUpdate(ctx, tenantID, planID, opts)
	if err != nil {
		t.Fatal(err)
	}
	typing := &typingCostWriter{CostWriter: f.costs, typeCost: func() {
		if _, err := f.costs.UpsertProviderCostRate(ctx, tenantID, domain.ProviderCostRate{
			Provider: "anthropic", Model: opusOut.model, TokenType: opusOut.tokenType, UnitCostCents: d("0.003"),
		}); err != nil {
			t.Fatalf("save the person's cost: %v", err)
		}
	}}
	registry, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(f.db, f.store, registry, f.pricingSvc, typing)
	if _, err := svc.ApplyUpdate(ctx, tenantID, planID, opts, p.Fingerprint); errs.Code(err) != CodePriceListChanged {
		t.Fatalf("update after a cost was saved: %v, want %s", err, CodePriceListChanged)
	}
	if after, _ := planRates(t, f, ctx, tenantID, planID); !maps.Equal(after, before) {
		t.Error("an update refused at a cost changed a price")
	}
	if got := costRates(t, f, ctx, tenantID)[opusOut]; got != "0.003 0.0001" {
		t.Errorf("the person's cost = %q, want 0.003, with the list's last rate 0.0001", got)
	}
}

// An update that changes no price or cost still records the list version:
// here a plan anthropic_style made takes ai_models. It writes the record
// and the plan's audit row, and no price. Updating an up-to-date plan then
// writes nothing.
func TestApplyUpdate_RecordOnlyThenNothing(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "update the record only")
	ctx := postgres.WithLivemode(context.Background(), false)
	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	planID := inst.CreatedObjects.PlanIDs[0]
	logger := audit.NewLogger(f.db)
	f.svc.SetAuditLogger(logger) // after the install: only the update's rows count
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE recipe_plans SET recipe_key = 'anthropic_style', recipe_version = '11.0.0' WHERE plan_id = $1`, planID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows := func() []string {
		got, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range got {
			out = append(out, e.ResourceType+" "+e.ResourceID)
		}
		return out
	}

	p, err := f.svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.UpToDate || len(p.Prices.Changes)+len(p.Prices.FollowsList)+len(p.Costs.Changes)+len(p.Costs.FollowsList) != 0 {
		t.Fatalf("preview = %+v, want no line and not up to date", p)
	}
	versions := countRows(t, f.db, tenantID, "plan_price_versions")
	if _, err := f.svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, p.Fingerprint); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if n := countRows(t, f.db, tenantID, "plan_price_versions"); n != versions {
		t.Errorf("price versions %d after a record-only update, want %d", n, versions)
	}
	if got := rows(); !slices.Equal(got, []string{"plan " + planID}) {
		t.Errorf("audit rows %q, want the plan's row only", got)
	}

	now, err := f.svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !now.UpToDate || now.From.Key != "ai_models" {
		t.Fatalf("preview after the update = from %v, up to date %v; want ai_models, up to date", now.From, now.UpToDate)
	}
	if _, err := f.svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, now.Fingerprint); err != nil {
		t.Fatalf("apply on an up-to-date plan: %v", err)
	}
	if got := rows(); len(got) != 1 {
		t.Errorf("audit rows %q after an update with nothing to change, want the earlier row only", got)
	}
}
