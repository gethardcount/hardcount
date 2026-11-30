package billing

import (
	"context"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// meteredMockSubs is mockSubs with a list of candidates that
// ListWithThresholds pages.
type meteredMockSubs struct {
	*mockSubs
	candidates []domain.Subscription
}

func (m *meteredMockSubs) ListWithThresholds(_ context.Context, _ bool, afterID string, limit int) ([]domain.Subscription, error) {
	return pageByID(m.candidates, afterID, limit), nil
}

// pageByID pages candidates by the id cursor, mirroring the store's drain
// contract (ORDER BY id ASC, id > afterID, LIMIT) so the scans' drain loops
// are exercised with real paging.
func pageByID(candidates []domain.Subscription, afterID string, limit int) []domain.Subscription {
	sorted := append([]domain.Subscription(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	var out []domain.Subscription
	for _, c := range sorted {
		if c.ID <= afterID {
			continue
		}
		out = append(out, c)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// setupMeteredEngine builds a minimal engine wired with mocks that mirror the
// natural-cycle setupEngine but with a single-meter, single-price plan: one
// subscription, sub_1, in its April 2026 period, with usageQty calls at $1
// and a $49 in_arrears base fee. Returns the engine, the wrapping mockSubs
// (for cycle-advance assertion), and the mock invoice store.
func setupMeteredEngine(thresholds *domain.BillingThresholds, usageQty int64) (*Engine, *meteredMockSubs, *mockInvoices) {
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
		BillingThresholds:         thresholds,
	}

	base := &mockSubs{
		subs:         map[string]domain.Subscription{"sub_1": sub},
		cycleUpdated: make(map[string]bool),
	}
	subs := &meteredMockSubs{
		mockSubs:   base,
		candidates: []domain.Subscription{sub},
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
