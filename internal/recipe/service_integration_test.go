package recipe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// recipeIntegrationFixture wires the real per-domain stores and services
// against a clean test database. Returned pieces are everything the tests
// need to instantiate a recipe and then count what landed in each table.
type recipeIntegrationFixture struct {
	db         *postgres.DB
	svc        *Service
	store      *PostgresStore
	pricingSvc *pricing.Service
	costs      *usage.PostgresStore
}

func newRecipeFixture(t *testing.T) *recipeIntegrationFixture {
	t.Helper()
	db := testutil.SetupTestDB(t)
	registry, err := Load()
	if err != nil {
		t.Fatalf("load recipe registry: %v", err)
	}
	pricingSvc := pricing.NewService(pricing.NewPostgresStore(db))
	store := NewPostgresStore(db)
	costs := usage.NewPostgresStore(db)
	svc := NewService(db, store, registry, pricingSvc, costs)
	return &recipeIntegrationFixture{
		db:         db,
		svc:        svc,
		store:      store,
		pricingSvc: pricingSvc,
		costs:      costs,
	}
}

// countRows runs a SELECT count(*) inside a tenant-scoped tx so RLS
// permits the read. Returns whatever the row count is for that tenant —
// other tenants' rows are filtered by RLS anyway.
func countRows(t *testing.T, db *postgres.DB, tenantID, table string) int {
	t.Helper()
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin count tx: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	q := fmt.Sprintf("SELECT count(*) FROM %s", table)
	if err := tx.QueryRowContext(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestService_Instantiate_BuildsFullGraph mirrors the design-doc acceptance
// test: ai_models produces 1 meter and 1 plan with its prices and record,
// and nothing else (ADR-130 §15). Counts come from direct
// SQL so there's no test-side double-counting via the same Store path the
// production code wrote through.
func TestService_Instantiate_BuildsFullGraph(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "ai models install")
	ctx := postgres.WithLivemode(context.Background(), false)

	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{
		CreatedBy: "operator@example.com",
	})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if inst.ID == "" {
		t.Fatal("expected RecipeInstance ID")
	}
	if inst.RecipeKey != "ai_models" {
		t.Errorf("RecipeKey: got %q", inst.RecipeKey)
	}
	if got, want := len(inst.CreatedObjects.MeterIDs), 1; got != want {
		t.Errorf("CreatedObjects.MeterIDs: got %d, want %d", got, want)
	}
	// Anthropic's 27 price sets × 5 token roles (ADR-044 matrix: 7 from the
	// v2/v3 catalog, 12 added by the 2026-07-26 refresh, 6 added on
	// 2026-10-22 (Fable 5.1, Mythos 5.1, Opus 5.5, Sonnet 5.5, and Haiku
	// 5.5's two prompt tiers), and 2 on 2026-11-23 (Fable 5.2, Mythos 5.2)),
	// then OpenAI's 224 prices.
	if got, want := len(inst.CreatedObjects.PriceIDs), 359; got != want {
		t.Errorf("CreatedObjects.PriceIDs: got %d, want %d", got, want)
	}
	if got, want := len(inst.CreatedObjects.PlanIDs), 1; got != want {
		t.Errorf("CreatedObjects.PlanIDs: got %d, want %d", got, want)
	}

	// Verify against the actual rows persisted in each domain's table.
	if n := countRows(t, f.db, tenantID, "meters"); n != 1 {
		t.Errorf("meters row count: got %d, want 1", n)
	}
	if n := countRows(t, f.db, tenantID, "plan_prices"); n != 359 {
		t.Errorf("plan_prices row count: got %d, want 359", n)
	}
	if n := countRows(t, f.db, tenantID, "plan_price_versions"); n != 359 {
		t.Errorf("plan_price_versions row count: got %d, want 359 (one each: the plan is new)", n)
	}
	if n := countRows(t, f.db, tenantID, "plans"); n != 1 {
		t.Errorf("plans row count: got %d, want 1", n)
	}
	if n := countRows(t, f.db, tenantID, "webhook_endpoints"); n != 0 {
		t.Errorf("webhook_endpoints row count: got %d, want 0", n)
	}
	if n := countRows(t, f.db, tenantID, "recipe_instances"); n != 1 {
		t.Errorf("recipe_instances row count: got %d, want 1", n)
	}
	if n := countRows(t, f.db, tenantID, "recipe_plans"); n != 1 {
		t.Errorf("recipe_plans row count: got %d, want 1", n)
	}
}

// failingPricingWriter wraps the real pricing writer and fails right after
// the plan and its prices are written on the install's transaction. Used to
// inject a mid-graph failure so the rollback path is exercised against real
// DB rows.
type failingPricingWriter struct {
	PricingWriter
}

func (f *failingPricingWriter) CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error) {
	if _, _, err := f.PricingWriter.CreatePlanWithPricesTx(ctx, tx, tenantID, p, prices); err != nil {
		return domain.Plan{}, nil, err
	}
	return domain.Plan{}, nil, errors.New("synthetic failure after the plan and its prices")
}

// TestService_Instantiate_AtomicityRollback fails partway through the
// graph build and verifies zero rows survive — the contract is "fully
// installed or not installed at all", with no orphan meters or prices to
// clean up by hand.
func TestService_Instantiate_AtomicityRollback(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "atomicity rollback")
	ctx := postgres.WithLivemode(context.Background(), false)

	failing := &failingPricingWriter{PricingWriter: f.pricingSvc}
	registry, err := Load()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	svc := NewService(f.db, NewPostgresStore(f.db), registry, failing, f.costs)

	_, err = svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err == nil {
		t.Fatal("expected synthetic failure to surface")
	}

	for _, tbl := range []string{
		"meters", "plans", "plan_prices", "plan_price_versions", "recipe_instances", "recipe_plans",
	} {
		if n := countRows(t, f.db, tenantID, tbl); n != 0 {
			t.Errorf("%s after rollback: got %d, want 0", tbl, n)
		}
	}
}

// typingCostWriter is the real cost store, except that a person saves a
// cost on another connection after the service reads the account's costs
// and before it writes any.
type typingCostWriter struct {
	CostWriter
	typeCost func()
	typed    bool
}

func (w *typingCostWriter) ProviderCostRatesTx(ctx context.Context, tx *sql.Tx) ([]domain.ProviderCostRate, error) {
	have, err := w.CostWriter.ProviderCostRatesTx(ctx, tx)
	if !w.typed {
		w.typed = true
		w.typeCost()
	}
	return have, err
}

// A person's cost is never overwritten by a new plan's costs. Saved while
// the plan is being made, after the request read the costs, it refuses the
// request with concurrent_change and nothing is made. There before the
// request, as on the retry, it is left alone and the plan is made.
func TestCreatePlan_LeavesAPersonsCostAlone(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "cost saved during a create")
	ctx := postgres.WithLivemode(context.Background(), false)
	typing := &typingCostWriter{CostWriter: f.costs, typeCost: func() {
		if _, err := f.costs.UpsertProviderCostRate(ctx, tenantID, domain.ProviderCostRate{
			Provider: "anthropic", Model: "claude-opus-4.5", TokenType: "output", UnitCostCents: decimal.RequireFromString("0.002"),
		}); err != nil {
			t.Fatalf("save the person's cost: %v", err)
		}
	}}
	svc := NewService(f.db, f.store, f.svc.registry, f.pricingSvc, typing)
	opus := tokenKey{"claude-opus-4.5", "output"}

	if _, err := svc.CreatePlan(ctx, tenantID, "ai_models", nil, PlanOptions{}); errs.Code(err) != "concurrent_change" {
		t.Fatalf("a cost saved during the create: %v, want concurrent_change", err)
	}
	for _, table := range []string{"meters", "plans", "plan_prices", "recipe_plans"} {
		if n := countRows(t, f.db, tenantID, table); n != 0 {
			t.Errorf("%s after the refusal: %d rows, want 0", table, n)
		}
	}
	if got := costRates(t, f, ctx, tenantID); len(got) != 1 || got[opus] != "0.002 -" {
		t.Errorf("costs after the refusal = %v, want only the person's 0.002", got)
	}

	if _, err := svc.CreatePlan(ctx, tenantID, "ai_models", nil, PlanOptions{}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := costRates(t, f, ctx, tenantID); len(got) == 1 || got[opus] != "0.002 -" {
		t.Errorf("after the retry: %d costs, opus-4.5 output %q; want the list's costs and the person's 0.002", len(got), got[opus])
	}
}

// TestService_Instantiate_RLSIsolation installs ai_models for tenant
// A and verifies tenant B sees no instance — both via the recipe store
// (GetByKey returns ErrNotFound) and via ListRecipes (Instantiated is nil
// for the same recipe key).
func TestService_Instantiate_RLSIsolation(t *testing.T) {
	f := newRecipeFixture(t)
	tenantA := testutil.CreateTestTenant(t, f.db, "tenant A")
	tenantB := testutil.CreateTestTenant(t, f.db, "tenant B")
	ctx := postgres.WithLivemode(context.Background(), false)

	if _, err := f.svc.Instantiate(ctx, tenantA, "ai_models", nil, InstantiateOptions{}); err != nil {
		t.Fatalf("Instantiate for A: %v", err)
	}

	if _, err := f.store.GetByKey(ctx, tenantB, "ai_models"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("tenant B should not see A's instance: got %v", err)
	}

	items, err := f.svc.ListRecipes(ctx, tenantB)
	if err != nil {
		t.Fatalf("ListRecipes(B): %v", err)
	}
	for _, item := range items {
		if item.Key == "ai_models" && item.Instantiated != nil {
			t.Errorf("tenant B sees A's ai_models installed: %+v", item.Instantiated)
		}
	}
}

// TestService_Instantiate_Idempotent proves apply is an idempotent EVENT
// (ADR-085): a second apply on an already-installed recipe is a no-op that
// returns the EXISTING instance — never a 409, never a duplicate plan, also
// when it carries another markup. The badge is the idempotency gate; it
// short-circuits before any write. The markup is kept as its number's
// string: " 12.50" reads "12.5".
func TestService_Instantiate_Idempotent(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "idempotent apply")
	ctx := postgres.WithLivemode(context.Background(), false)

	first, err := f.svc.Instantiate(ctx, tenantID, "ai_models", map[string]any{markupKey: " 12.50"}, InstantiateOptions{})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	plansAfterFirst := countRows(t, f.db, tenantID, "plans")
	metersAfterFirst := countRows(t, f.db, tenantID, "meters")
	pricesAfterFirst := countRows(t, f.db, tenantID, "plan_prices")

	second, err := f.svc.Instantiate(ctx, tenantID, "ai_models", map[string]any{markupKey: "50"}, InstantiateOptions{})
	if err != nil {
		t.Fatalf("re-apply must be a no-op, not an error: %v", err)
	}
	if second.ID != first.ID || second.Overrides[markupKey] != "12.5" {
		t.Errorf("re-apply returned instance %q with markup %v, want the existing %q with 12.5 (idempotent)", second.ID, second.Overrides[markupKey], first.ID)
	}

	// No duplicate objects — the badge gated the re-apply before any write.
	if n := countRows(t, f.db, tenantID, "recipe_instances"); n != 1 {
		t.Errorf("recipe_instances after re-apply: got %d, want 1", n)
	}
	if n := countRows(t, f.db, tenantID, "plans"); n != plansAfterFirst {
		t.Errorf("plans after re-apply: got %d, want %d (no duplicate plan)", n, plansAfterFirst)
	}
	if n := countRows(t, f.db, tenantID, "meters"); n != metersAfterFirst {
		t.Errorf("meters after re-apply: got %d, want %d", n, metersAfterFirst)
	}
	if n := countRows(t, f.db, tenantID, "plan_prices"); n != pricesAfterFirst {
		t.Errorf("plan_prices after re-apply: got %d, want %d", n, pricesAfterFirst)
	}
}

// TestService_Instantiate_GeneratesFreshPlanOnCollision proves the born-unique
// plan model (ADR-085): a plan already holding the recipe's default plan_code —
// with billing config the recipe never declares — does NOT block apply and is
// NEVER adopted or mutated. The recipe generates a fresh plan under a uniquified
// code (ai_api_pro_2), wired to the tokens meter (so usage bills), and leaves
// the operator's plan untouched. Mutation-verify: reinstate adopt-by-code and
// this fails — the recipe would 409 or wire its graph onto the divergent plan.
func TestService_Instantiate_GeneratesFreshPlanOnCollision(t *testing.T) {
	f := newRecipeFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, f.db, "born-unique plan")

	// Operator already has a foreign plan under the recipe's default plan_code.
	pre, _, err := f.pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: "ai_api_pro", Name: "Operator Pro", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("pre-create plan: %v", err)
	}

	if _, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{}); err != nil {
		t.Fatalf("apply must succeed by generating a fresh plan, not refuse: %v", err)
	}

	// Two plans now: the operator's ai_api_pro + the recipe's uniquified one.
	plans, _, err := f.pricingSvc.ListPlansPage(ctx, tenantID, 100, 0)
	if err != nil {
		t.Fatalf("ListPlansPage: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans: got %d, want 2 (operator's + recipe's fresh)", len(plans))
	}
	var recipePlan domain.Plan
	for _, p := range plans {
		if p.ID != pre.ID {
			recipePlan = p
		}
	}
	if recipePlan.Code != "ai_api_pro_2" {
		t.Errorf("generated plan code: got %q, want ai_api_pro_2 (uniquified, incumbent never renamed)", recipePlan.Code)
	}
	now := time.Now()
	if pp, err := f.pricingSvc.PlanPricesFrom(ctx, tenantID, recipePlan.ID, now, now); err != nil || len(pp.AtPin) == 0 {
		t.Errorf("generated plan must price the tokens meter — else usage silently bills $0 (prices %v, %v)", pp.AtPin, err)
	}

	// The operator's plan is untouched.
	got, err := f.pricingSvc.GetPlan(ctx, tenantID, pre.ID)
	if err != nil {
		t.Fatalf("GetPlan: %v", err)
	}
	if got.Code != "ai_api_pro" || got.Name != "Operator Pro" {
		t.Errorf("operator's plan was mutated: code=%s name=%s, want ai_api_pro/Operator Pro (never touched)", got.Code, got.Name)
	}
	if pp, err := f.pricingSvc.PlanPricesFrom(ctx, tenantID, pre.ID, now, now); err != nil || len(pp.AtPin) != 0 {
		t.Errorf("operator's plan gained prices: %v, %v", pp.AtPin, err)
	}
}

// countRowsMode is countRows with an explicit mode — RLS scopes the count to
// that mode's rows (post-0157 recipe_instances included).
func countRowsMode(t *testing.T, db *postgres.DB, tenantID, table string, live bool) int {
	t.Helper()
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), live), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin count tx (live=%v): %v", live, err)
	}
	defer postgres.Rollback(tx)
	var n int
	q := fmt.Sprintf("SELECT count(*) FROM %s", table)
	if err := tx.QueryRowContext(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("count %s (live=%v): %v", table, live, err)
	}
	return n
}

// TestService_Instantiate_LivemodePartitioned is the regression test for the
// livemode-blind badge (migration 0157). Before the fix recipe_instances had
// no livemode column, so a test-mode install's badge gated the live-mode
// install of the same recipe: the live apply returned the TEST instance as a
// "no-op" and Live showed "Installed" with zero live pricing objects. Each
// mode must install independently and stay idempotent within itself.
func TestService_Instantiate_LivemodePartitioned(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "livemode partitioned install")
	testCtx := postgres.WithLivemode(context.Background(), false)
	liveCtx := postgres.WithLivemode(context.Background(), true)

	testInst, err := f.svc.Instantiate(testCtx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err != nil {
		t.Fatalf("test-mode apply: %v", err)
	}

	// The live-mode apply must be a REAL install, not a no-op against the
	// test badge: fresh instance, fresh live objects.
	liveInst, err := f.svc.Instantiate(liveCtx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err != nil {
		t.Fatalf("live-mode apply after test-mode apply: %v", err)
	}
	if liveInst.ID == testInst.ID {
		t.Fatalf("live-mode apply no-op'd against the test-mode badge (returned instance %s) — the livemode-blind bug is back", testInst.ID)
	}
	for _, tbl := range []string{"recipe_instances", "plans", "meters", "plan_prices"} {
		if n := countRowsMode(t, f.db, tenantID, tbl, true); n == 0 {
			t.Errorf("%s: live mode has 0 rows after live apply — install landed in the wrong mode", tbl)
		}
	}

	// Badges are mode-scoped in both directions.
	got, err := f.store.GetByKey(testCtx, tenantID, "ai_models")
	if err != nil || got.ID != testInst.ID {
		t.Errorf("test-mode badge: got (%v, %v), want instance %s", got.ID, err, testInst.ID)
	}
	got, err = f.store.GetByKey(liveCtx, tenantID, "ai_models")
	if err != nil || got.ID != liveInst.ID {
		t.Errorf("live-mode badge: got (%v, %v), want instance %s", got.ID, err, liveInst.ID)
	}

	// Idempotency still holds WITHIN each mode: re-apply is a no-op.
	again, err := f.svc.Instantiate(liveCtx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err != nil {
		t.Fatalf("live re-apply: %v", err)
	}
	if again.ID != liveInst.ID {
		t.Errorf("live re-apply minted a new instance %s, want existing %s", again.ID, liveInst.ID)
	}
	if n := countRowsMode(t, f.db, tenantID, "plans", true); n != 1 {
		t.Errorf("live plans after re-apply: got %d, want 1 (no duplicate)", n)
	}
}

// TestService_Instantiate_AdoptsAMeterOtherPlansPrice: a meter has no price
// and its prices are on the plans (ADR-130 §1, §15), so an install that
// adopts a meter another plan prices puts its own prices on its own new plan
// and changes nothing on the other plan. The install's currency is the new
// plan's; the other plan's currency does not matter, because a price takes
// its plan's currency. (Before ADR-130 the recipe added rules to the shared
// meter, which repriced every plan that billed it, so installs were refused
// on a meter in use or in another currency.)
func TestService_Instantiate_AdoptsAMeterOtherPlansPrice(t *testing.T) {
	f := newRecipeFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, f.db, "adopt a meter in use")

	tokens, err := f.pricingSvc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{
		EventName: "tokens", Name: "Tokens", Unit: "tokens",
	})
	if err != nil {
		t.Fatalf("pre-create meter: %v", err)
	}
	custom := pricing.PriceInput{MeterID: tokens.ID, DimensionMatch: map[string]string{"model": "gpt-4o", "token_type": "input"},
		PriceShape: domain.PriceShape{UnitAmountCents: decimal.RequireFromString("0.0004")}}
	operator, _, err := f.pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: "operator_usd", Name: "Operator USD", Currency: "USD",
		Prices: []pricing.PriceInput{custom},
	})
	if err != nil {
		t.Fatalf("pre-create plan: %v", err)
	}
	if _, err := f.pricingSvc.AddPrice(ctx, tenantID, operator.ID, pricing.PriceInput{
		MeterID: tokens.ID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.RequireFromString("0.0001")},
	}, false); err != nil {
		t.Fatalf("pre-create catch-all: %v", err)
	}
	before, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, operator.ID)
	if err != nil {
		t.Fatalf("list prices: %v", err)
	}

	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", map[string]any{"currency": "EUR"}, InstantiateOptions{})
	if err != nil {
		t.Fatalf("an EUR install over a meter a USD plan prices: %v", err)
	}
	if len(inst.CreatedObjects.MeterIDs) != 1 || inst.CreatedObjects.MeterIDs[0] != tokens.ID {
		t.Errorf("created meters = %v, want the adopted %s", inst.CreatedObjects.MeterIDs, tokens.ID)
	}
	if len(inst.CreatedObjects.PlanIDs) != 1 {
		t.Fatalf("created plans = %v, want one", inst.CreatedObjects.PlanIDs)
	}
	recipePlan, err := f.pricingSvc.GetPlan(ctx, tenantID, inst.CreatedObjects.PlanIDs[0])
	if err != nil || recipePlan.Currency != "EUR" {
		t.Errorf("recipe plan = %+v (%v), want EUR", recipePlan, err)
	}
	after, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, operator.ID)
	if err != nil {
		t.Fatalf("list prices: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("operator plan prices: %d after the install, %d before", len(after), len(before))
	}
	for i := range before {
		if after[i].ID != before[i].ID || !after[i].UnitAmountCents.Equal(before[i].UnitAmountCents) || after[i].UpdatedAt != before[i].UpdatedAt {
			t.Errorf("operator price %s changed: %+v → %+v", before[i].ID, before[i], after[i])
		}
	}
}
