package recipe

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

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
// the id of each price with exactly a model and a token type, by those.
func planRates(t *testing.T, f *recipeIntegrationFixture, ctx context.Context, tenantID, planID string) (map[string]string, map[tokenKey]string) {
	t.Helper()
	prices, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, planID)
	if err != nil {
		t.Fatal(err)
	}
	rates, ids := map[string]string{}, map[tokenKey]string{}
	for _, p := range prices {
		rates[p.ID] = p.UnitAmountCents.String()
		if len(p.DimensionMatch) == 2 {
			ids[tokenKey{p.DimensionMatch["model"], p.DimensionMatch["token_type"]}] = p.ID
		}
	}
	return rates, ids
}

// costRates returns each of the account's costs by model and token type,
// as "<rate> <rate the list last wrote>", the second "-" when no list
// wrote it.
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
	checkPriceList(t, f, ctx, tenantID, planID, "0.9.0")

	// The person's changes: an edited price, a price typed to today's
	// listed amount, a changed cost and a cost typed at today's amount.
	for k, rate := range map[tokenKey]decimal.Decimal{opusOut: d("0.0042"), sonnetIn: listRate(t, cur, sonnetIn)} {
		if _, err := f.pricingSvc.EditPrice(ctx, tenantID, planID, ids[k], domain.PriceShape{UnitAmountCents: rate}, false); err != nil {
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
	applied, err := svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, false, p.Fingerprint)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Fingerprint != p.Fingerprint {
		t.Errorf("the update made %s, want the preview %s", applied.Fingerprint, p.Fingerprint)
	}

	// Exactly the listed prices changed, each to the list's rate, and the
	// listed add is the one new price.
	pricesAfter, idsAfter := planRates(t, f, ctx, tenantID, planID)
	listed := map[string]string{} // price id → the list's rate, for each rate line
	for _, l := range p.Prices.Changes {
		if l.PriceID != "" {
			listed[l.PriceID] = l.ListUnitAmountCents.String()
		}
	}
	for id, rate := range pricesAfter {
		before, had := pricesBefore[id]
		want, isListed := listed[id]
		switch {
		case !had && (id != idsAfter[sonnetCache] || rate != listRate(t, cur, sonnetCache).String()):
			t.Errorf("new price %s at %s, want only sonnet-4.5 cache_read, at the list's rate", id, rate)
		case had && isListed && rate != want:
			t.Errorf("price %s = %s, want the list's %s", id, rate, want)
		case had && !isListed && rate != before:
			t.Errorf("price %s = %s, not listed, want it as it was, %s", id, rate, before)
		}
	}
	if len(pricesAfter) != len(pricesBefore)+1 {
		t.Errorf("%d prices after the update, want %d and the one add", len(pricesAfter), len(pricesBefore))
	}
	if pricesAfter[idsAfter[opusOut]] != "0.0042" || pricesAfter[idsAfter[retired]] != "0.0001" {
		t.Errorf("edited price %s, retired model's %s; want both as they were", pricesAfter[idsAfter[opusOut]], pricesAfter[idsAfter[retired]])
	}

	// Exactly the listed costs changed; the person's cost stayed, and the
	// cost at today's amount is now recorded as the list's.
	costsAfter := costRates(t, f, ctx, tenantID)
	var changed []tokenKey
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

	checkPriceList(t, f, ctx, tenantID, planID, cur.Version)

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

// checkPriceList checks the price list the plan's detail names: ai_models
// at the given version, with no markup, for Anthropic.
func checkPriceList(t *testing.T, f *recipeIntegrationFixture, ctx context.Context, tenantID, planID, version string) {
	t.Helper()
	l, err := f.pricingSvc.PlanPriceList(ctx, tenantID, planID)
	if err != nil {
		t.Fatal(err)
	}
	if l == nil || l.Key != "ai_models" || l.Version != version || !l.MarkupPercent.IsZero() || !slices.Equal(l.Providers, []string{"anthropic"}) {
		t.Errorf("price list = %+v, want ai_models %s, markup 0, anthropic", l, version)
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
// price_list_changed: after a price a person edited since the preview, and
// after a cost a person saved or deleted while the update ran.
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
	if _, err := f.pricingSvc.EditPrice(ctx, tenantID, planID, ids[tokenKey{"claude-opus-4.5", "input"}], domain.PriceShape{UnitAmountCents: d("0.0006")}, false); err != nil {
		t.Fatal(err)
	}
	before, _ := planRates(t, f, ctx, tenantID, planID)
	if _, err := f.svc.ApplyUpdate(ctx, tenantID, planID, opts, false, p.Fingerprint); errs.Code(err) != CodePriceListChanged {
		t.Fatalf("update after a price edit: %v, want %s", err, CodePriceListChanged)
	}
	if after, _ := planRates(t, f, ctx, tenantID, planID); !maps.Equal(after, before) {
		t.Error("a refused update changed a price")
	}

	// Each case puts the opus-4.5 output cost where the update would write
	// it, previews, then has a person change it after the update read the
	// costs. Raw SQL sets the cost: an older list's install reaches the
	// same state (TestApplyUpdate_FromAnOlderList).
	registry, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	opusOut := tokenKey{"claude-opus-4.5", "output"}
	save := func() {
		if _, err := f.costs.UpsertProviderCostRate(ctx, tenantID, domain.ProviderCostRate{
			Provider: "anthropic", Model: opusOut.model, TokenType: opusOut.tokenType, UnitCostCents: d("0.003"),
		}); err != nil {
			t.Fatalf("save the person's cost: %v", err)
		}
	}
	remove := func() {
		costs, err := f.costs.ListProviderCostRates(ctx, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range costs {
			if c.Model == opusOut.model && c.TokenType == opusOut.tokenType {
				if err := f.costs.DeleteProviderCostRate(ctx, tenantID, c.ID); err != nil {
					t.Fatalf("delete the cost: %v", err)
				}
			}
		}
	}
	listOut := listRate(t, registry.byKey["ai_models"], opusOut).String()
	for _, c := range []struct {
		name        string
		rate, wrote string // the cost before the preview, and the list's last rate (NULL: none)
		during      func()
		after       string // the cost after the refused update, as costRates gives it
	}{
		{"a cost the list wrote at an older rate, saved by hand", "0.0001", "0.0001", save, "0.003 0.0001"},
		{"a cost the list wrote at an older rate, deleted", "0.0001", "0.0001", remove, ""},
		{"a cost typed at the list's rate, saved by hand", listOut, "NULL", save, "0.003 -"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
			if err != nil {
				t.Fatal(err)
			}
			defer postgres.Rollback(tx)
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents, list_unit_cost_cents)
				VALUES ($1, 'anthropic', $2, $3, $4::numeric, NULLIF($5, 'NULL')::numeric)
				ON CONFLICT (tenant_id, livemode, provider, model, token_type)
				DO UPDATE SET unit_cost_cents = EXCLUDED.unit_cost_cents, list_unit_cost_cents = EXCLUDED.list_unit_cost_cents`,
				tenantID, opusOut.model, opusOut.tokenType, c.rate, c.wrote); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			p, err := f.svc.PreviewUpdate(ctx, tenantID, planID, opts)
			if err != nil {
				t.Fatal(err)
			}
			svc := NewService(f.db, f.store, registry, f.pricingSvc, &typingCostWriter{CostWriter: f.costs, typeCost: c.during})
			if _, err := svc.ApplyUpdate(ctx, tenantID, planID, opts, false, p.Fingerprint); errs.Code(err) != CodePriceListChanged {
				t.Fatalf("update: %v, want %s", err, CodePriceListChanged)
			}
			if after, _ := planRates(t, f, ctx, tenantID, planID); !maps.Equal(after, before) {
				t.Error("a refused update changed a price")
			}
			if got := costRates(t, f, ctx, tenantID)[opusOut]; got != c.after {
				t.Errorf("the cost = %q, want %q", got, c.after)
			}
		})
	}
}

// An update that changes no price or cost still records the list version:
// here a plan anthropic_style made takes ai_models. It writes the record
// and the plan's audit row, and no price.
func TestApplyUpdate_RecordOnly(t *testing.T) {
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
	// Raw SQL: the record of a plan anthropic_style made (the 00288
	// backfill), which no install makes now.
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
	if _, err := f.svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, false, p.Fingerprint); err != nil {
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
		t.Errorf("preview after the update = from %v, up to date %v; want ai_models, up to date", now.From, now.UpToDate)
	}
}

// An update applied from now on a used plan answers from_now, and each
// price it writes is saved from_now, so it counts in the running periods.
// The preview still says next_period: that is the update's default.
func TestApplyUpdate_FromNowOnAUsedPlan(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "update from now")
	ctx := postgres.WithLivemode(context.Background(), false)
	current, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := current.Get("ai_models")
	old := olderList(cur, []tokenKey{{"claude-opus-4.5", "input"}, {"claude-haiku-4.5", "output"}})
	oldSvc := NewService(f.db, f.store, &Registry{byKey: map[string]domain.Recipe{"ai_models": old}}, f.pricingSvc, f.costs)
	inst, err := oldSvc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	planID := inst.CreatedObjects.PlanIDs[0]
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('hc_cus_ufn', $1, 'ufn', 'ufn')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status,
			started_at, current_billing_period_start, current_billing_period_end, next_billing_at)
		VALUES ('hc_sub_ufn', $1, 'ufn', 'ufn', 'hc_cus_ufn', $2, 'active', $3, $3, $4, $4)`, tenantID, planID, now.AddDate(0, 0, -5), now.AddDate(0, 0, 25)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	svc := NewService(f.db, f.store, current, f.pricingSvc, f.costs)
	p, err := svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Effective != "next_period" || len(p.Prices.Changes) == 0 {
		t.Fatalf("preview: effective %s, %d price changes; want next_period and some", p.Effective, len(p.Prices.Changes))
	}
	applied, err := svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, true, p.Fingerprint)
	if err != nil {
		t.Fatalf("apply from now: %v", err)
	}
	read, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(read)
	var flagged int
	if err := read.QueryRowContext(ctx, `SELECT count(*) FROM plan_price_versions WHERE from_now`).Scan(&flagged); err != nil {
		t.Fatal(err)
	}
	if applied.Effective != "from_now" || flagged != len(p.Prices.Changes) {
		t.Errorf("applied: effective %s, %d versions saved from_now; want from_now and one for each of the %d price changes", applied.Effective, flagged, len(p.Prices.Changes))
	}
}
