package usage

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// fakeTokenLookup resolves the cost-dashboard token to a fixed customer.
// It runs under TxBypass in production, so it intentionally does NOT read
// livemode from ctx — it returns the customer's stored mode instead.
type fakeTokenLookup struct {
	cust domain.Customer
}

func (f fakeTokenLookup) GetByCostDashboardToken(_ context.Context, _ string) (domain.Customer, error) {
	return f.cust, nil
}

// recordingLister captures the livemode it was scoped to via ctx, mirroring
// how a real TxTenant read derives its RLS mode from postgres.Livemode(ctx).
type recordingLister struct {
	gotLivemode bool
	called      bool
}

func (r *recordingLister) ActiveByCustomer(ctx context.Context, _, _ string) (domain.Subscription, bool, error) {
	r.called = true
	r.gotLivemode = testutil.MustLivemode(ctx)
	return domain.Subscription{}, false, nil
}

func (r *recordingLister) ListCustomerRecordsInWindow(context.Context, string, string, time.Time, time.Time) ([]domain.Subscription, error) {
	return nil, nil
}

// TestCostDashboard_PinsCustomerLivemode is the regression test for the
// public cost-dashboard route 500ing for test-mode customers. The route
// arrives with no livemode on ctx; the assembler must pin the resolved
// customer's mode before any TxTenant read. Without the pin, ctx has no mode
// and every TxTenant read fails with postgres.ErrLivemodeUnset.
func TestCostDashboard_PinsCustomerLivemode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		custLivemode bool
	}{
		{name: "test-mode customer pins livemode=false", custLivemode: false},
		{name: "live-mode customer pins livemode=true", custLivemode: true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			lookup := fakeTokenLookup{cust: domain.Customer{
				ID:       "hc_cus_test",
				TenantID: "hc_ten_test",
				Livemode: tt.custLivemode,
			}}
			lister := &recordingLister{}

			// The usage view only binds the page's instant: with no active
			// subscriptions the assembler short-circuits on the
			// no_subscription branch after pinning livemode, which is
			// exactly the path we assert.
			a := NewCostDashboardAssembler(lookup, usageViewForTest(), lister, &fakeCredits{})
			a.SetLiveBalanceReader(&fakeLive{})
			purchases := &fakePurchases{}
			a.SetPurchases(purchases)

			// ctx deliberately carries NO livemode — the public route is
			// unauthenticated and never set one. The fix must pin it from
			// the resolved customer.
			_, err := a.GetByToken(context.Background(), "hc_pcd_whatever")
			if err != nil {
				t.Fatalf("GetByToken returned error: %v", err)
			}

			if !lister.called {
				t.Fatal("subscription lister was never called; assembler short-circuited before the pinned-ctx read")
			}
			if lister.gotLivemode != tt.custLivemode {
				t.Fatalf("downstream read scoped to livemode=%v, want %v (livemode not pinned from customer)",
					lister.gotLivemode, tt.custLivemode)
			}
			// What the customer can buy depends on the mode: Stripe is
			// connected per mode.
			if purchases.calls != 1 || purchases.gotLivemode != tt.custLivemode {
				t.Errorf("purchase offer read %d times, in livemode=%v; want once in %v", purchases.calls, purchases.gotLivemode, tt.custLivemode)
			}
		})
	}
}
