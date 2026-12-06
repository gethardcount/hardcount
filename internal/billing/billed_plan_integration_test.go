package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/usage"
)

// billedPlan creates a monthly USD plan that prices its own meter at 1c a
// call, and returns both. A plan bills only usage, so a fixture that needs
// each period to make an invoice gives the subscription usage (useEveryMonth).
// The meter is the plan's own, so one customer can hold a subscription on
// each such plan.
func billedPlan(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, code string) (domain.Plan, domain.Meter) {
	t.Helper()
	svc := pricing.NewService(pricing.NewPostgresStore(db))
	meter, err := svc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{EventName: code + "_calls", Name: code + " calls", Unit: "calls"})
	if err != nil {
		t.Fatalf("meter of plan %s: %v", code, err)
	}
	plan, _, err := svc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: code, Name: code, Currency: "USD", BillingInterval: domain.BillingMonthly,
		Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("plan %s: %v", code, err)
	}
	return plan, meter
}

// useEveryMonth writes units calls for the customer on the meter on the
// second day of each of the twelve months from start, so every monthly period
// in that year has usage to bill. It writes through the store, which checks
// no instant, so the calls may be dated after the real now.
func useEveryMonth(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, customerID, meterID string, start time.Time, units int64) {
	t.Helper()
	store := usage.NewPostgresStore(db)
	for m := 0; m < 12; m++ {
		if _, err := store.Ingest(ctx, tenantID, domain.UsageEvent{
			CustomerID: customerID, MeterID: meterID, Quantity: decimal.NewFromInt(units),
			Timestamp: start.AddDate(0, m, 1),
		}); err != nil {
			t.Fatalf("usage in month %d: %v", m, err)
		}
	}
}
