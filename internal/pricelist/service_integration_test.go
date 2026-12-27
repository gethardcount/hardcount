package pricelist

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/usage"
)

// integrationFixture wires the real per-domain stores and services
// against a clean test database. Returned pieces are everything the tests
// need to make a plan from a list and then count what landed in each table.
type integrationFixture struct {
	db         *postgres.DB
	svc        *Service
	store      *PostgresStore
	pricingSvc *pricing.Service
	costs      *usage.PostgresStore
}

func newIntegrationFixture(t *testing.T) *integrationFixture {
	t.Helper()
	db := testutil.SetupTestDB(t)
	registry, err := Load()
	if err != nil {
		t.Fatalf("load price lists: %v", err)
	}
	pricingSvc := pricing.NewService(pricing.NewPostgresStore(db))
	store := NewPostgresStore()
	costs := usage.NewPostgresStore(db)
	svc := testparts.Fill(NewService(db, store, registry, pricingSvc, costs))
	return &integrationFixture{
		db:         db,
		svc:        svc,
		store:      store,
		pricingSvc: pricingSvc,
		costs:      costs,
	}
}

// allProviders makes a plan with every price of the list.
var allProviders = CreatePlanInput{Name: "AI API", Code: "ai_api_pro"}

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

// A plan made from the list comes with the list's meter, prices, record and
// costs, counted in SQL, and with nothing else.
func TestCreatePlan_BuildsFullGraph(t *testing.T) {
	f := newIntegrationFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "full graph")
	ctx := postgres.WithLivemode(context.Background(), false)
	if _, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", allProviders); err != nil {
		t.Fatal(err)
	}
	// Anthropic's 27 price sets × 5 token roles, then OpenAI's 224 prices;
	// a cost for each but the 70 for long prompts.
	for table, want := range map[string]int{
		"meters": 1, "plans": 1, "plan_prices": 359, "plan_price_versions": 359,
		"plan_price_lists": 1, "provider_cost_rates": 289, "webhook_endpoints": 0,
	} {
		if n := countRows(t, f.db, tenantID, table); n != want {
			t.Errorf("%s: %d rows, want %d", table, n, want)
		}
	}
}

// failingPricingWriter wraps the real pricing writer and fails right after
// the plan and its prices are written on the request's transaction. Used to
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

// failingEmitter refuses every audit row.
type failingEmitter struct{}

func (failingEmitter) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	return errors.New("synthetic audit failure")
}

// A create that fails part way, or whose audit row cannot be saved, leaves
// nothing behind.
func TestCreatePlan_FailsWhole(t *testing.T) {
	f := newIntegrationFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	unaudited := testparts.Fill(NewService(f.db, f.store, f.svc.registry, f.pricingSvc, f.costs))
	unaudited.SetAuditLogger(failingEmitter{})
	for name, svc := range map[string]*Service{
		"after the prices": testparts.Fill(NewService(f.db, f.store, f.svc.registry, &failingPricingWriter{PricingWriter: f.pricingSvc}, f.costs)),
		"at the audit row": unaudited,
	} {
		tenantID := testutil.CreateTestTenant(t, f.db, "fails "+name)
		if _, err := svc.CreatePlan(ctx, tenantID, "ai_models", allProviders); err == nil || !strings.Contains(err.Error(), "synthetic") {
			t.Fatalf("%s: %v, want the synthetic failure", name, err)
		}
		for _, table := range []string{"meters", "plans", "plan_prices", "plan_price_versions", "plan_price_lists", "provider_cost_rates"} {
			if n := countRows(t, f.db, tenantID, table); n != 0 {
				t.Errorf("%s: %s has %d rows, want 0", name, table, n)
			}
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
	f := newIntegrationFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "cost saved during a create")
	ctx := postgres.WithLivemode(context.Background(), false)
	typing := &typingCostWriter{CostWriter: f.costs, typeCost: func() {
		if _, err := f.costs.UpsertProviderCostRateAudited(ctx, tenantID, domain.ProviderCostRate{
			Provider: "anthropic", Model: "claude-opus-4.5", TokenType: "output", UnitCostCents: decimal.RequireFromString("0.002"),
		}, nil); err != nil {
			t.Fatalf("save the person's cost: %v", err)
		}
	}}
	svc := testparts.Fill(NewService(f.db, f.store, f.svc.registry, f.pricingSvc, typing))
	opus := tokenKey{"claude-opus-4.5", "output"}

	if _, err := svc.CreatePlan(ctx, tenantID, "ai_models", allProviders); errs.Code(err) != "concurrent_change" {
		t.Fatalf("a cost saved during the create: %v, want concurrent_change", err)
	}
	for _, table := range []string{"meters", "plans", "plan_prices", "plan_price_lists"} {
		if n := countRows(t, f.db, tenantID, table); n != 0 {
			t.Errorf("%s after the refusal: %d rows, want 0", table, n)
		}
	}
	if got := costRates(t, f, ctx, tenantID); len(got) != 1 || got[opus] != "0.002 -" {
		t.Errorf("costs after the refusal = %v, want only the person's 0.002", got)
	}

	if _, err := svc.CreatePlan(ctx, tenantID, "ai_models", allProviders); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := costRates(t, f, ctx, tenantID); len(got) == 1 || got[opus] != "0.002 -" {
		t.Errorf("after the retry: %d costs, opus-4.5 output %q; want the list's costs and the person's 0.002", len(got), got[opus])
	}
}

// A plan made from the list uses the account's meter with the list's event
// name, and changes nothing on another plan with prices on that meter.
func TestCreatePlan_AdoptsAMeterOtherPlansPrice(t *testing.T) {
	f := newIntegrationFixture(t)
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

	made, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", CreatePlanInput{Name: "AI EUR", Code: "ai_eur", Currency: "EUR"})
	if err != nil {
		t.Fatalf("an EUR plan over a meter a USD plan prices: %v", err)
	}
	if n := countRows(t, f.db, tenantID, "meters"); n != 1 || made.Prices[0].MeterID != tokens.ID {
		t.Errorf("%d meters, the plan's price on %s; want the one meter %s", n, made.Prices[0].MeterID, tokens.ID)
	}
	if made.Currency != "EUR" {
		t.Errorf("currency %s, want EUR", made.Currency)
	}
	after, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, operator.ID)
	if err != nil {
		t.Fatalf("list prices: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("operator plan prices: %d after the create, %d before", len(after), len(before))
	}
	for i := range before {
		if after[i].ID != before[i].ID || !after[i].UnitAmountCents.Equal(before[i].UnitAmountCents) || after[i].UpdatedAt != before[i].UpdatedAt {
			t.Errorf("operator price %s changed: %+v → %+v", before[i].ID, before[i], after[i])
		}
	}
}
