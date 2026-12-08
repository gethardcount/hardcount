package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestCustomerDetail_UnknownCustomer404s pins the fix for the walked
// "200 empty shell" class (post-billing closeout, open item 2): the
// per-customer overview used to skip the customer lookup, so a typo'd or
// cross-tenant id answered 200 with everything empty — "this customer has
// nothing" — instead of 404 "no such customer". It now resolves the
// customer first. Cross-tenant behaves exactly
// like nonexistent (RLS hides the row), so there is still no existence
// oracle — just an honest 404.
func TestCustomerDetail_UnknownCustomer404s(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 15*time.Second)
	defer cancel()

	tenantA := testutil.CreateTestTenant(t, db, "Detail 404 A")
	tenantB := testutil.CreateTestTenant(t, db, "Detail 404 B")

	customers := customer.NewPostgresStore(db)
	subs := subscription.NewPostgresStore(db)
	invoices := invoice.NewPostgresStore(db)
	h := newCustomerDetailHandler(customers, subs, invoices)

	// A real customer in tenant B — used to prove cross-tenant ids 404
	// under tenant A, same as made-up ids.
	cB, err := customers.Create(ctx, tenantB, domain.Customer{DisplayName: "Tenant B Cust"})
	if err != nil {
		t.Fatalf("create tenant-B customer: %v", err)
	}
	// A real customer in tenant A — the 200 control: the same routes
	// must still answer for a customer that exists (an existence check
	// that 404s everything would also "pass" the negative cases).
	cA, err := customers.Create(ctx, tenantA, domain.Customer{DisplayName: "Tenant A Cust"})
	if err != nil {
		t.Fatalf("create tenant-A customer: %v", err)
	}

	r := chi.NewRouter()
	r.Get("/customers/{customer_id}/overview", h.overview)

	do := func(customerID string) int {
		req := httptest.NewRequest("GET", "/customers/"+customerID+"/overview", nil).
			WithContext(auth.WithTenantID(ctx, tenantA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}

	if got := do("hc_cus_does_not_exist"); got != http.StatusNotFound {
		t.Errorf("overview: made-up id = %d, want 404", got)
	}
	if got := do(cB.ID); got != http.StatusNotFound {
		t.Errorf("overview: cross-tenant id = %d, want 404 (indistinguishable from nonexistent)", got)
	}
	if got := do(cA.ID); got != http.StatusOK {
		t.Errorf("overview: real customer = %d, want 200 — the existence check must not 404 the world", got)
	}
}

// A failed subscription or invoice read answers 500. The overview used to
// drop the error and answer 200 as if the customer had no plan (#1554).
func TestCustomerDetail_ReadErrorIs500(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 15*time.Second)
	defer cancel()

	tenantID := testutil.CreateTestTenant(t, db, "Detail read error")
	customers := customer.NewPostgresStore(db)
	c, err := customers.Create(ctx, tenantID, domain.Customer{DisplayName: "Read Error Cust"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	// Every read on a closed pool fails.
	pool, err := sql.Open("pgx", "postgres://closed.invalid/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = pool.Close()
	closed := postgres.NewDB(pool, time.Second)

	for name, h := range map[string]*customerDetailHandler{
		"subscription read": newCustomerDetailHandler(customers, subscription.NewPostgresStore(closed), invoice.NewPostgresStore(db)),
		"invoice read":      newCustomerDetailHandler(customers, subscription.NewPostgresStore(db), invoice.NewPostgresStore(closed)),
	} {
		r := chi.NewRouter()
		r.Get("/customers/{customer_id}/overview", h.overview)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/customers/"+c.ID+"/overview", nil).WithContext(auth.WithTenantID(ctx, tenantID)))
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s fails: overview = %d, want 500", name, rec.Code)
		}
	}
}
