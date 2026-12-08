package pricing

import (
	"context"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

func TestCreateMeter(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()

	t.Run("valid", func(t *testing.T) {
		m, err := svc.CreateMeter(ctx, "tenant1", CreateMeterInput{EventName: "api_calls", Name: "API Calls"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if m.EventName != "api_calls" || m.Unit != "unit" {
			t.Errorf("got %+v, want event_name api_calls, unit unit", m)
		}
	})
	t.Run("missing event_name", func(t *testing.T) {
		if _, err := svc.CreateMeter(ctx, "tenant1", CreateMeterInput{Name: "test"}); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestCreatePlan(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	plan := func(code string) CreatePlanInput {
		return CreatePlanInput{Code: code, Name: code, Currency: "usd"}
	}

	t.Run("valid", func(t *testing.T) {
		p, prices, err := svc.CreatePlan(ctx, "tenant1", plan("pro"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.Code != "pro" || p.Status != domain.PlanActive || p.Currency != "USD" {
			t.Errorf("got %+v", p)
		}
		if len(prices) != 0 {
			t.Errorf("prices = %v, want none", prices)
		}
	})
	t.Run("missing code", func(t *testing.T) {
		if _, _, err := svc.CreatePlan(ctx, "tenant1", plan("")); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("duplicate code", func(t *testing.T) {
		_, _, _ = svc.CreatePlan(ctx, "tenant1", plan("dup"))
		if _, _, err := svc.CreatePlan(ctx, "tenant1", plan("dup")); err == nil {
			t.Fatal("expected error for duplicate code")
		}
	})
	t.Run("invalid status", func(t *testing.T) {
		in := plan("arch")
		in.Status = "archived"
		if _, _, err := svc.CreatePlan(ctx, "tenant1", in); errs.Field(err) != "status" {
			t.Fatalf("got %v, want a refusal on status", err)
		}
	})
}

// TestCreatePlan_PricesChecked: each price of POST /v1/plans is checked
// before anything is written, and a refusal names it by its index.
func TestCreatePlan_PricesChecked(t *testing.T) {
	ctx := context.Background()
	one := decimal.NewFromInt(1)
	perUnit := domain.PriceShape{UnitAmountCents: one}
	long := strings.Repeat("k", 101)
	tooMany := map[string]string{}
	for i := 0; i < 17; i++ {
		tooMany[string(rune('a'+i))] = "v"
	}
	for _, tc := range []struct {
		name, field string
		price       PriceInput
	}{
		{"no meter", "prices[1].meter_id", PriceInput{PriceShape: perUnit}},
		{"17 labels", "prices[1].dimension_match", PriceInput{MeterID: "m", DimensionMatch: tooMany, PriceShape: perUnit}},
		{"an empty label name", "prices[1].dimension_match", PriceInput{MeterID: "m", DimensionMatch: map[string]string{" ": "v"}, PriceShape: perUnit}},
		{"an empty value", "prices[1].dimension_match", PriceInput{MeterID: "m", DimensionMatch: map[string]string{"model": ""}, PriceShape: perUnit}},
		{"a 101-character name", "prices[1].dimension_match", PriceInput{MeterID: "m", DimensionMatch: map[string]string{long: "v"}, PriceShape: perUnit}},
		{"a 101-character value", "prices[1].dimension_match", PriceInput{MeterID: "m", DimensionMatch: map[string]string{"model": long}, PriceShape: perUnit}},
		{"a negative rate", "prices[1].unit_amount_cents", PriceInput{MeterID: "m", PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(-1)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			_, _, err := NewService(store).CreatePlan(ctx, "t", CreatePlanInput{
				Code: "p", Name: "p", Currency: "USD",
				Prices: []PriceInput{{MeterID: "m", PriceShape: perUnit}, tc.price},
			})
			if got := errs.Field(err); got != tc.field {
				t.Fatalf("got %v (field %q), want a refusal on %s", err, got, tc.field)
			}
			if len(store.plans) != 0 || len(store.prices) != 0 {
				t.Error("a refused plan or price was stored")
			}
		})
	}
	// The limits are inclusive: 16 labels of 100 characters are taken.
	sixteen := map[string]string{}
	for i := 0; i < 16; i++ {
		sixteen[strings.Repeat(string(rune('a'+i)), 100)] = strings.Repeat("v", 100)
	}
	if _, prices, err := NewService(newMemStore()).CreatePlan(ctx, "t", CreatePlanInput{
		Code: "p", Name: "p", Currency: "USD",
		Prices: []PriceInput{{MeterID: "m", DimensionMatch: sixteen, PriceShape: perUnit}},
	}); err != nil || len(prices) != 1 {
		t.Fatalf("16 labels of 100 characters: %v", err)
	}
}

// A zero rate is legal: a free dimension. A negative rate is refused: a
// discount is a credit (ADR-039).
func TestAddPrice_ZeroRatesAllowedNegativeRefused(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		shape domain.PriceShape
		ok    bool
	}{
		{"a free price", domain.PriceShape{}, true},
		{"a negative rate", domain.PriceShape{UnitAmountCents: decimal.NewFromInt(-1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			plan, _ := seedPlanWithPrice(store, "t")
			meterID := store.prices["hc_prc_1"].MeterID
			before := len(store.writes)
			_, err := NewService(store).AddPrice(ctx, "t", plan.ID, PriceInput{MeterID: meterID, DimensionMatch: map[string]string{"model": "a"}, PriceShape: tc.shape}, false)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if !tc.ok && len(store.writes) != before {
				t.Error("a refused price reached the store")
			}
		})
	}
}

// TestEditPrice_CheckedBeforeTheStore: an edit's shape is checked as an
// add's is, and only the content reaches the store; the store answers when
// it applies.
func TestEditPrice_CheckedBeforeTheStore(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	plan, price := seedPlanWithPrice(store, "t")
	svc := NewService(store)
	if _, err := svc.EditPrice(ctx, "t", plan.ID, price.ID, domain.PriceShape{UnitAmountCents: decimal.NewFromInt(-1)}, false); errs.Field(err) != "unit_amount_cents" {
		t.Fatalf("a negative rate: %v, want a refusal on unit_amount_cents", err)
	}
	if len(store.writes) != 0 {
		t.Fatal("a refused edit reached the store")
	}
	store.used[plan.ID] = true
	pw, err := svc.EditPrice(ctx, "t", plan.ID, price.ID, domain.PriceShape{UnitAmountCents: decimal.NewFromInt(3)}, false)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if pw.Effective != EffectiveNextPeriod || !pw.Price.UnitAmountCents.Equal(decimal.NewFromInt(3)) {
		t.Errorf("edit on a used plan answered %+v, want next_period at 3", pw)
	}
	if len(store.writes) != 1 || store.writes[0].Op != PriceEdit || store.writes[0].PriceID != price.ID {
		t.Errorf("store writes = %+v, want one edit of %s", store.writes, price.ID)
	}
}

func TestUpdatePlan(t *testing.T) {
	ctx := context.Background()
	svc := NewService(newMemStore())
	created, _, err := svc.CreatePlan(ctx, "tenant1", CreatePlanInput{
		Code: "basic", Name: "Basic", Currency: "USD",
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, _, err := svc.UpdatePlan(ctx, "tenant1", created.ID, UpdatePlanInput{Name: "Basic Plus"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated.Name != "Basic Plus" {
		t.Errorf("got %+v", updated)
	}
	// A new name over 255 characters is refused, as create refuses it
	// (#1055). A plan that already has one can still be saved with it.
	long := strings.Repeat("a", 256)
	if _, _, err := svc.UpdatePlan(ctx, "tenant1", created.ID, UpdatePlanInput{Name: long}); errs.Field(err) != "name" {
		t.Errorf("new 256-character name: err = %v, want a 422 on name", err)
	}
	p := svc.store.(*memStore).plans[created.ID]
	p.Name = long
	svc.store.(*memStore).plans[created.ID] = p
	if _, _, err := svc.UpdatePlan(ctx, "tenant1", created.ID, UpdatePlanInput{Name: long, Status: "archived"}); err != nil {
		t.Errorf("unchanged 256-character name: err = %v, want the save to pass", err)
	}
}

// TestUpdatePlan_UsedPlan: name, description and status change at once,
// also on a plan a subscription is on.
func TestUpdatePlan_UsedPlan(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	svc := NewService(store)
	p, _, err := svc.CreatePlan(ctx, "tenant1", CreatePlanInput{
		Code: "guard", Name: "Guard", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	store.used[p.ID] = true
	desc := "New description"
	updated, _, err := svc.UpdatePlan(ctx, "tenant1", p.ID, UpdatePlanInput{Name: "Renamed", Description: &desc, Status: "archived"})
	if err != nil {
		t.Fatalf("display-only mutation should be allowed: %v", err)
	}
	if updated.Name != "Renamed" || updated.Description != desc || updated.Status != domain.PlanArchived {
		t.Errorf("got %+v", updated)
	}
}
