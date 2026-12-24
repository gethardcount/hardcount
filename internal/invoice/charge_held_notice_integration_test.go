package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestGet_ChargeHeld_NoticeOffersNoRetry: while a retry holds a failed
// invoice, its notice says the charge is being confirmed and offers no
// action. Once the hold is released, or has ended without a release, the
// decline notice and its Retry come back.
func TestGet_ChargeHeld_NoticeOffersNoRetry(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Charge Held Notice")
	store := invoice.NewPostgresStore(db)
	svc := testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db)))
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-HELD-NOTICE")
	if _, _, err := store.MarkPaymentFailedReportingTransition(ctx, tenantID, inv.ID, failureReport("pi_declined", "Your card was declined."), nil); err != nil {
		t.Fatalf("report decline: %v", err)
	}

	hold, err := store.ClaimManualCollect(ctx, tenantID, inv.ID)
	if err != nil || !hold.Held() {
		t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}
	got, err := svc.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention == nil || got.Attention.Code != "payment.charge_held" || len(got.Attention.Actions) != 0 {
		t.Fatalf("held: attention %+v, want payment.charge_held with no action", got.Attention)
	}

	if err := store.ReleaseChargeHold(ctx, tenantID, inv.ID, hold); err != nil {
		t.Fatalf("release: %v", err)
	}
	got, err = svc.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention == nil || got.Attention.Code != "payment.declined" {
		t.Errorf("released: attention %+v, want payment.declined", got.Attention)
	}

	if hold, err = store.ClaimManualCollect(ctx, tenantID, inv.ID); err != nil || !hold.Held() {
		t.Fatalf("second claim: held=%v err=%v", hold.Held(), err)
	}
	setHoldAgo(t, db, inv.ID, time.Minute)
	got, err = svc.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !offersRetry(got.Attention) {
		t.Errorf("ended hold: attention %+v, want payment.declined with Retry: the next Collect takes an ended hold", got.Attention)
	}
}

func offersRetry(a *domain.Attention) bool {
	if a == nil || a.Code != "payment.declined" {
		return false
	}
	for _, act := range a.Actions {
		if act.Code == domain.AttentionActionRetryPayment {
			return true
		}
	}
	return false
}
