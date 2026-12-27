package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

type fixedZoneSettings struct{ tz string }

func (f fixedZoneSettings) Get(context.Context, string) (domain.TenantSettings, error) {
	return domain.TenantSettings{Timezone: f.tz}, nil
}

// strictFixture is the customer's plan route and the subscription read routes
// through the real router, the idempotency middleware and Postgres.
type strictFixture struct {
	t      *testing.T
	db     *postgres.DB
	ctx    context.Context
	tenant string
	custID string
	planID string
	srv    http.Handler
	now    time.Time
}

func newStrictFixture(t *testing.T, name string) *strictFixture {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)

	custs := customer.NewPostgresStore(db)
	cust, err := custs.Create(ctx, tenantID, domain.Customer{ExternalID: "cus_strict", DisplayName: "Strict"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	ps := pricing.NewPostgresStore(db)
	plan, err := ps.CreatePlan(ctx, tenantID, domain.Plan{
		Code: "strict", Name: "Strict", Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	svc := NewTestService(NewPostgresStore(db), nil)
	svc.SetPlanReader(ps)
	svc.SetCustomerReader(custs)
	svc.SetSettingsReader(fixedZoneSettings{tz: "America/New_York"})
	h := testparts.Fill(NewHandler(svc))
	routes := chi.NewRouter()
	routes.Mount("/subscriptions", h.Routes())
	routes.Mount("/customers/{id}/plan", h.CustomerPlanRoutes())

	return &strictFixture{
		t: t, db: db, ctx: ctx, tenant: tenantID, custID: cust.ID, planID: plan.ID,
		srv: middleware.Idempotency(db, nil)(routes),
		now: time.Date(2026, 3, 5, 15, 0, 0, 0, time.UTC),
	}
}

func (f *strictFixture) post(body, idemKey string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/customers/"+f.custID+"/plan", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	reqCtx := clock.WithEffectiveNow(auth.WithCaller(f.ctx, auth.Caller{TenantID: f.tenant, KeyID: "key_test"}), f.now)
	rr := httptest.NewRecorder()
	f.srv.ServeHTTP(rr, req.WithContext(reqCtx))
	return rr
}

func (f *strictFixture) subCount() int {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenant)
	if err != nil {
		f.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(f.ctx, `SELECT count(*) FROM subscriptions WHERE customer_id = $1`, f.custID).Scan(&n); err != nil {
		f.t.Fatalf("count subscriptions: %v", err)
	}
	return n
}

// body builds a plan-move body with plan_id plus extra raw JSON members.
func (f *strictFixture) body(extra string) string {
	b := `{"plan_id":"` + f.planID + `"`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

// TestMovePlan_UnknownFieldRefused is D-05: a key the plan body does not
// define, such as `billing_cycle_anchor` (the Stripe field), the `items` array
// earlier releases took, or the removed usage cap's `usage_cap_units`, is a
// 422 naming it, not dropped while the caller gets a 200 for a plan that
// ignores it. Nothing is written, and the 422 is not cached under the
// Idempotency-Key, so the corrected retry with the same key moves the
// customer.
func TestMovePlan_UnknownFieldRefused(t *testing.T) {
	f := newStrictFixture(t, "Strict Move Unknown Field")

	for _, c := range []struct{ key, extra, param string }{
		{"idem-strict-1", `"billing_cycle_anchor":1772668800`, "billing_cycle_anchor"},
		{"", `"items":[{"plan_id":"` + f.planID + `"}]`, "items"},
		{"", `"usage_cap_units":100`, "usage_cap_units"},
	} {
		rr := f.post(f.body(c.extra), c.key)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status %d, want 422; body %s", c.param, rr.Code, rr.Body.String())
		}
		if e := decodeEnvelope(t, rr); e.Error.Param != c.param {
			t.Errorf("param: got %q, want %q", e.Error.Param, c.param)
		}
		if n := f.subCount(); n != 0 {
			t.Fatalf("a refused move (%s) wrote %d subscription rows", c.param, n)
		}
	}

	// Corrected body under the SAME key: the 422 was released, not cached.
	rr := f.post(f.body(""), "idem-strict-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("corrected retry with the same key: status %d, want 200; body %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Idempotent-Replayed") != "" {
		t.Fatal("corrected retry was a replay of the refusal")
	}
	if n := f.subCount(); n != 1 {
		t.Fatalf("corrected retry left %d subscription rows, want 1", n)
	}
}

// TestGetSubscription_NoUsageCapKeys: responses (and the lifecycle webhooks,
// which carry the same domain.Subscription) no longer carry the cap fields.
func TestGetSubscription_NoUsageCapKeys(t *testing.T) {
	f := newStrictFixture(t, "Strict Get No Cap Keys")

	sub, err := NewPostgresStore(f.db).Create(f.ctx, f.tenant, domain.Subscription{
		Code: "shape-1", DisplayName: "Shape", CustomerID: f.custID, Status: domain.SubscriptionActive,
		CurrentBillingPeriodStart: &f.now, CurrentBillingPeriodEnd: bivPE(f.now), PlanID: f.planID,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/subscriptions/"+sub.ID, nil)
	reqCtx := clock.WithEffectiveNow(auth.WithTenantID(f.ctx, f.tenant), f.now)
	get := httptest.NewRecorder()
	f.srv.ServeHTTP(get, req.WithContext(reqCtx))
	if get.Code != http.StatusOK {
		t.Fatalf("get: status %d; body %s", get.Code, get.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(get.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	for _, key := range []string{"usage_cap_units", "overage_action"} {
		if v, ok := raw[key]; ok {
			t.Errorf("GET /v1/subscriptions/{id} still carries %s=%s", key, v)
		}
	}
}
