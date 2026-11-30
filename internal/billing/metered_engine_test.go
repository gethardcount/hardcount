package billing

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// setupMeteredEngine builds a minimal engine wired with mocks that mirror the
// natural-cycle setupEngine but with a single-meter, single-price plan: one
// subscription, sub_1, in its April 2026 period, with usageQty calls at $1
// and a $49 in_arrears base fee. Returns the engine, the mockSubs (for
// cycle-advance assertion), and the mock invoice store.
func setupMeteredEngine(usageQty int64) (*Engine, *mockSubs, *mockInvoices) {
	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	nextBilling := periodEnd

	sub := domain.Subscription{
		ID: "sub_1", TenantID: "t1", CustomerID: "cus_1",
		Items: []domain.SubscriptionItem{
			{ID: "subitem_1", PlanID: "pln_1"},
		},
		Status:                    domain.SubscriptionActive,
		BillingTime:               domain.BillingTimeCalendar,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
		NextBillingAt:             &nextBilling,
	}

	subs := &mockSubs{
		subs:         map[string]domain.Subscription{"sub_1": sub},
		cycleUpdated: make(map[string]bool),
	}

	usage := &mockUsage{
		totals: map[string]int64{
			"mtr_api": usageQty,
		},
	}

	pricing := &mockPricing{
		plans: map[string]domain.Plan{
			"pln_1": {
				ID: "pln_1", Name: "Pro Plan", Currency: "USD",
				BillingInterval: domain.BillingMonthly,
				BaseAmountCents: 4900,
			},
		},
		meters: map[string]domain.Meter{
			"mtr_api": {ID: "mtr_api", Name: "API Calls", Unit: "calls"},
		},
		prices: map[string][]domain.PlanPrice{
			"pln_1": {priceOf("prc_api", "mtr_api", domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(100)})},
		},
	}

	invoices := &mockInvoices{}

	engine := wireBaseTax(NewEngine(subs, usage, pricing, invoices, nil, &mockSettings{}, nil, nil, nil))
	return engine, subs, invoices
}
