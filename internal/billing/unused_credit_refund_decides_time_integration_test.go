package billing_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// refundUnusedCreditThroughTheRoute buys a top-up and refunds its unused
// credit through the route, on real stores, with at bound on the request as
// the API binds a request's instant, and returns the note.
func refundUnusedCreditThroughTheRoute(t *testing.T, name string, at time.Time) domain.CreditNote {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	settings := tenant.NewSettingsStore(db)
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_" + tenantID, DisplayName: name})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	creditSvc := credit.NewService(credit.NewPostgresStore(db))
	invStore := invoice.NewPostgresStore(db)
	invStore.SetCommitFunder(creditSvc)
	invStore.SetInvoiceNumberer(settings)
	invSvc := testparts.Fill(invoice.NewService(invStore, clock.Real(), settings))
	invSvc.SetTopupTaxer(testutil.UntaxedTopups{DB: db})
	topup := buyTopup(t, ctx, invSvc, tenantID, cust.ID, 10000, 10000)
	svc := newUnusedCreditRefundService(db, invStore, creditSvc, settings)
	route := chi.NewRouter()
	route.Post("/{id}", testparts.Fill(creditnote.NewHandler(svc, creditnote.HandlerDeps{})).RefundUnusedCredit)
	req := httptest.NewRequest("POST", "/"+topup.ID, strings.NewReader(`{"reason":"Lost card dispute","all_unused_credit":true}`))
	req = req.WithContext(clock.WithEffectiveNow(auth.WithTenantID(ctx, tenantID), at))
	rec := httptest.NewRecorder()
	route.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("refund: %d %s; want 201", rec.Code, rec.Body.String())
	}
	var cn domain.CreditNote
	if err := json.Unmarshal(rec.Body.Bytes(), &cn); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return cn
}

// On the real stores, through the route that refunds the unused credit: the
// refund runs on the request's instant (here a fixed past instant, not the
// machine's), and its note is created and issued at it.
func TestUnusedCreditRefund_IsAtTheRequestsInstant(t *testing.T) {
	at := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	cn := refundUnusedCreditThroughTheRoute(t, "Unused Credit Refund Request Instant", at)
	if !cn.CreatedAt.Equal(at) || cn.IssuedAt == nil || !cn.IssuedAt.Equal(at) {
		t.Errorf("created_at %v, issued_at %v; want both at the request's %v", cn.CreatedAt, cn.IssuedAt, at)
	}
}
