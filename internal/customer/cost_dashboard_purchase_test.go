package customer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/ratelimit"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// recordingStarter records the purchase it was asked to start.
type recordingStarter struct {
	calls            int
	tenant, customer string
	live             bool
	actor            string
}

func (s *recordingStarter) StartCustomerTopup(ctx context.Context, tenantID, customerID string, _ int64) (string, error) {
	s.calls++
	s.tenant, s.customer, s.actor = tenantID, customerID, auth.CustomerActorID(ctx)
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	s.live = live
	return "https://billing.example.test/invoice/hc_pinv_x", nil
}

// limiterSays allows every purchase, or refuses each and says to wait wait.
type limiterSays struct {
	allowed bool
	wait    time.Duration
}

func (l limiterSays) Allow(string) (time.Duration, bool) {
	return l.wait, l.allowed
}

// The purchase route starts the purchase for the token's customer, in its
// mode and as its actor. It refuses an archived customer, and a customer
// past their purchases with the wait until the next one, without starting
// one.
func TestStartPurchase_ForTheTokensCustomer(t *testing.T) {
	store := newMemoryStore()
	svc := testparts.Fill(NewService(store))
	ctx := context.Background()
	cust, err := svc.Create(ctx, "tenant1", CreateInput{ExternalID: "cus_bob", DisplayName: "Bob"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	token, err := svc.RotateCostDashboardToken(ctx, "tenant1", cust.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	for _, c := range []struct {
		name       string
		archived   bool
		limiter    limiterSays
		wantCode   int
		wantCalls  int
		retryAfter string
		wantWords  string
	}{
		{"a purchase", false, limiterSays{allowed: true}, http.StatusCreated, 1, "", ""},
		{"an archived customer", true, limiterSays{allowed: true}, http.StatusConflict, 0, "", ""},
		{"past their purchases", false, limiterSays{wait: 6 * time.Minute}, http.StatusTooManyRequests, 0, "360", "Try again in 6 minutes."},
		{"the next one under a minute away", false, limiterSays{wait: 40 * time.Second}, http.StatusTooManyRequests, 0, "40", "Try again in 1 minute."},
	} {
		t.Run(c.name, func(t *testing.T) {
			stored := store.customers[cust.ID]
			stored.Status = domain.CustomerStatusActive
			if c.archived {
				stored.Status = domain.CustomerStatusArchived
			}
			store.customers[cust.ID] = stored
			starter := &recordingStarter{}
			h := testparts.Fill(NewHandler(svc))
			h.SetPurchases(starter, c.limiter)
			rr := httptest.NewRecorder()
			h.PublicCostDashboardRoutes().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/"+token+"/topups", strings.NewReader(`{"amount_cents":2000}`)))
			if rr.Code != c.wantCode || starter.calls != c.wantCalls || rr.Header().Get("Retry-After") != c.retryAfter {
				t.Fatalf("got %d with %d purchases started, Retry-After %q; want %d with %d, %q: %s",
					rr.Code, starter.calls, rr.Header().Get("Retry-After"), c.wantCode, c.wantCalls, c.retryAfter, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), c.wantWords) {
				t.Errorf("body %s, want %q", rr.Body.String(), c.wantWords)
			}
			if c.wantCalls == 1 && (starter.tenant != "tenant1" || starter.customer != cust.ID || starter.actor != cust.ID || starter.live != cust.Livemode) {
				t.Errorf("started for tenant %q customer %q actor %q live %v; want tenant1, %s as customer and actor, live %v",
					starter.tenant, starter.customer, starter.actor, starter.live, cust.ID, cust.Livemode)
			}
		})
	}
}

// Each customer has their own ten purchases, whichever link starts them.
func TestStartPurchase_CountsEachCustomerOnTheirOwn(t *testing.T) {
	svc := testparts.Fill(NewService(newMemoryStore()))
	ctx := context.Background()
	h := testparts.Fill(NewHandler(svc))
	h.SetPurchases(&recordingStarter{}, ratelimit.New(PurchasesPerHour, time.Hour))
	newLink := func(customerID string) string {
		token, err := svc.RotateCostDashboardToken(ctx, "tenant1", customerID)
		if err != nil {
			t.Fatalf("rotate: %v", err)
		}
		return token
	}
	buy := func(token string) int {
		rr := httptest.NewRecorder()
		h.PublicCostDashboardRoutes().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/"+token+"/topups", strings.NewReader(`{"amount_cents":2000}`)))
		return rr.Code
	}
	bob, err := svc.Create(ctx, "tenant1", CreateInput{ExternalID: "cus_bob", DisplayName: "Bob"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	ann, err := svc.Create(ctx, "tenant1", CreateInput{ExternalID: "cus_ann", DisplayName: "Ann"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	link := newLink(bob.ID)
	for i := range 10 {
		if got := buy(link); got != http.StatusCreated {
			t.Fatalf("purchase %d of 10: status %d, want 201", i+1, got)
		}
	}
	if got := buy(newLink(bob.ID)); got != http.StatusTooManyRequests {
		t.Errorf("an eleventh purchase, from a new link: status %d, want 429", got)
	}
	if got := buy(newLink(ann.ID)); got != http.StatusCreated {
		t.Errorf("another customer's first purchase: status %d, want 201", got)
	}
}
