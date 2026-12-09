package usage

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// fakePurchases answers the purchase offer and records how it was asked.
type fakePurchases struct {
	offer       *CostDashboardPurchase
	err         error
	calls       int
	gotLivemode bool
}

func (f *fakePurchases) PurchaseOffer(ctx context.Context, _, _ string) (*CostDashboardPurchase, error) {
	f.calls++
	f.gotLivemode = testutil.MustLivemode(ctx)
	return f.offer, f.err
}

// The cost link says what the customer can buy from it, with or without a
// plan: the offer read in the customer's mode. An archived customer, whose
// purchase is refused, is offered nothing. A failed read fails the response.
func TestCostDashboard_PurchaseBlock(t *testing.T) {
	bob := domain.Customer{ID: "cus_1", TenantID: "t1", Livemode: true}
	offer := &CostDashboardPurchase{Currency: "USD", MinAmountCents: 500}
	read := func(cust domain.Customer, subs SubscriptionLister, p *fakePurchases) (*CostDashboardPurchase, error) {
		t.Helper()
		usageView, _, _ := usageFixture(domain.RatedSubscription{})
		a := NewCostDashboardAssembler(fakeTokenLookup{cust: cust}, usageView, subs, &fakeCredits{})
		a.SetLiveBalanceReader(&fakeLive{})
		a.SetPurchases(p)
		got, err := a.GetByToken(context.Background(), "hc_pcd_x")
		if err != nil {
			return nil, err
		}
		return got.(CostDashboardProjection).Purchase, nil
	}
	_, _, onPlan := usageFixture(domain.RatedSubscription{})

	for name, subs := range map[string]SubscriptionLister{"no plan": &recordingLister{}, "on a plan": onPlan} {
		t.Run("the offer, "+name, func(t *testing.T) {
			p := &fakePurchases{offer: offer}
			got, err := read(bob, subs, p)
			if err != nil {
				t.Fatalf("GetByToken: %v", err)
			}
			if got == nil || *got != *offer || !p.gotLivemode {
				t.Errorf("purchase %+v asked in live mode %v; want %+v from a live-mode read", got, p.gotLivemode, *offer)
			}
		})
	}

	t.Run("an archived customer is offered nothing", func(t *testing.T) {
		archived := bob
		archived.Status = domain.CustomerStatusArchived
		p := &fakePurchases{offer: offer}
		got, err := read(archived, &recordingLister{}, p)
		if err != nil {
			t.Fatalf("GetByToken: %v", err)
		}
		if got != nil || p.calls != 0 {
			t.Errorf("purchase %+v after %d reads; want none, unasked", got, p.calls)
		}
	})

	t.Run("a failed read fails the response", func(t *testing.T) {
		boom := errors.New("settings unavailable")
		if _, err := read(bob, &recordingLister{}, &fakePurchases{err: boom}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the offer read's", err)
		}
	})
}
