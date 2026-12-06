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
		return CreatePlanInput{Code: code, Name: code, Currency: "usd", BillingInterval: domain.BillingMonthly}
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
	t.Run("invalid billing interval", func(t *testing.T) {
		in := plan("weekly")
		in.BillingInterval = "weekly"
		if _, _, err := svc.CreatePlan(ctx, "tenant1", in); err == nil {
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
	perUnit := domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: one}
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
		{"an unknown mode", "prices[1].mode", PriceInput{MeterID: "m", PriceShape: domain.PriceShape{Mode: "flat", UnitAmountCents: one}}},
		{"a negative rate", "prices[1].unit_amount_cents", PriceInput{MeterID: "m", PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(-1)}}},
		{"a package of size 0", "prices[1].package_size", PriceInput{MeterID: "m", PriceShape: domain.PriceShape{Mode: domain.PricingPackage, PackageAmountCents: one}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			_, _, err := NewService(store).CreatePlan(ctx, "t", CreatePlanInput{
				Code: "p", Name: "p", Currency: "USD", BillingInterval: domain.BillingMonthly,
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
		Code: "p", Name: "p", Currency: "USD", BillingInterval: domain.BillingMonthly,
		Prices: []PriceInput{{MeterID: "m", DimensionMatch: sixteen, PriceShape: perUnit}},
	}); err != nil || len(prices) != 1 {
		t.Fatalf("16 labels of 100 characters: %v", err)
	}
}

// Zero rates are legal: a free dimension, or an included allowance ("first
// 1M tokens free, then $2/M", a $0 first graduated tier). Negative rates
// are refused: a discount is a credit (ADR-039).
func TestAddPrice_ZeroRatesAllowedNegativeRefused(t *testing.T) {
	ctx := context.Background()
	upTo := int64(1_000_000)
	for _, tc := range []struct {
		name  string
		shape domain.PriceShape
		ok    bool
	}{
		{"a free per_unit price", domain.PriceShape{Mode: domain.PricingPerUnit}, true},
		{"a free first tier", domain.PriceShape{Mode: domain.PricingGraduated, Tiers: []domain.RatingTier{
			{UpTo: &upTo, UnitAmountCents: decimal.Zero}, {UpTo: nil, UnitAmountCents: decimal.RequireFromString("0.0002")},
		}}, true},
		{"a free package", domain.PriceShape{Mode: domain.PricingPackage, PackageSize: 1000}, true},
		{"a negative per_unit rate", domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(-1)}, false},
		{"a negative tier", domain.PriceShape{Mode: domain.PricingGraduated, Tiers: []domain.RatingTier{{UpTo: nil, UnitAmountCents: decimal.NewFromInt(-1)}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			plan, _ := seedPlanWithPrice(store, "t")
			meterID := store.prices["hc_prc_1"].MeterID
			before := len(store.writes)
			_, err := NewService(store).AddPrice(ctx, "t", plan.ID, PriceInput{MeterID: meterID, DimensionMatch: map[string]string{"model": "a"}, PriceShape: tc.shape})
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
	upTo := int64(100)
	if _, err := svc.EditPrice(ctx, "t", plan.ID, price.ID, domain.PriceShape{Mode: domain.PricingGraduated, Tiers: []domain.RatingTier{
		{UpTo: &upTo, UnitAmountCents: decimal.NewFromInt(1)},
	}}); errs.Field(err) != "tiers" {
		t.Fatalf("a bounded last tier: %v, want a refusal on tiers", err)
	}
	if len(store.writes) != 0 {
		t.Fatal("a refused edit reached the store")
	}
	store.used[plan.ID] = true
	pw, err := svc.EditPrice(ctx, "t", plan.ID, price.ID, domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(3)})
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
		Code: "basic", Name: "Basic", Currency: "USD", BillingInterval: domain.BillingMonthly,
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := svc.UpdatePlan(ctx, "tenant1", created.ID, UpdatePlanInput{Name: "Basic Plus"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated.Name != "Basic Plus" {
		t.Errorf("got %+v", updated)
	}
}

// TestUpdatePlan_UsedPlan: name, description, tax_code and status change at
// once, also on a plan a subscription is on.
func TestUpdatePlan_UsedPlan(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	svc := NewService(store)
	p, _, err := svc.CreatePlan(ctx, "tenant1", CreatePlanInput{
		Code: "guard", Name: "Guard", Currency: "USD", BillingInterval: domain.BillingMonthly,
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	store.used[p.ID] = true
	desc, tax := "New description", "txcd_10000000"
	updated, err := svc.UpdatePlan(ctx, "tenant1", p.ID, UpdatePlanInput{Name: "Renamed", Description: &desc, TaxCode: &tax, Status: "archived"})
	if err != nil {
		t.Fatalf("display-only mutation should be allowed: %v", err)
	}
	if updated.Name != "Renamed" || updated.Description != desc || updated.TaxCode != tax || updated.Status != domain.PlanArchived {
		t.Errorf("got %+v", updated)
	}
}

// TestCreateOverride_Checked: an override names a customer and a price and
// takes a price's shape, checked as a price's is (ADR-130 §6).
func TestCreateOverride_Checked(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	_, price := seedPlanWithPrice(store, "t1")
	svc := NewService(store)
	shape := domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(5)}

	if _, err := svc.CreateOverride(ctx, "t1", CreateOverrideInput{PriceID: price.ID, PriceShape: shape}); errs.Field(err) != "customer_id" {
		t.Errorf("no customer: %v, want a refusal on customer_id", err)
	}
	if _, err := svc.CreateOverride(ctx, "t1", CreateOverrideInput{CustomerID: "cus_1", PriceShape: shape}); errs.Field(err) != "price_id" {
		t.Errorf("no price: %v, want a refusal on price_id", err)
	}
	a, b := int64(100), int64(50)
	if _, err := svc.CreateOverride(ctx, "t1", CreateOverrideInput{CustomerID: "cus_1", PriceID: price.ID, PriceShape: domain.PriceShape{
		Mode: domain.PricingGraduated, Tiers: []domain.RatingTier{{UpTo: &a, UnitAmountCents: decimal.NewFromInt(10)}, {UpTo: &b, UnitAmountCents: decimal.NewFromInt(5)}},
	}}); errs.Field(err) != "tiers" {
		t.Errorf("tiers that do not increase: %v, want a refusal on tiers", err)
	}
	if len(store.overrides) != 0 {
		t.Fatal("a refused override was stored")
	}
	o, err := svc.CreateOverride(ctx, "t1", CreateOverrideInput{CustomerID: "cus_1", PriceID: price.ID, PriceShape: shape, Reason: "  negotiated "})
	if err != nil {
		t.Fatalf("create override: %v", err)
	}
	if o.PriceID != price.ID || !o.UnitAmountCents.Equal(decimal.NewFromInt(5)) || o.Reason != "negotiated" {
		t.Errorf("override = %+v", o)
	}
}
