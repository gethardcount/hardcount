package invoice

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// Collect refuses a card the bank refused for good on this invoice (#966;
// decided 2026-10-22): the charge cannot succeed, and the card networks charge
// merchants for retrying it. Nothing reaches Stripe and the charge hold is
// released.
// Any other last decline, including one that asks the customer to confirm the
// payment, still charges.
func TestCollectPayment_RefusesACardRefusedForGood(t *testing.T) {
	for _, tc := range []struct {
		lastDecline string
		wantCode    int
	}{
		{"lost_card", http.StatusConflict},
		{"stolen_card", http.StatusConflict},
		{"insufficient_funds", http.StatusOK},
		{"authentication_required", http.StatusOK},
		{"", http.StatusOK},
	} {
		t.Run("last decline "+tc.lastDecline, func(t *testing.T) {
			ctx := context.Background()
			store := newMemStore()
			inv, err := store.Create(ctx, "t1", domain.Invoice{
				InvoiceNumber: "INV-001", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
				AmountDueCents: 5000, CustomerID: "cus_1", Currency: "USD",
			})
			if err != nil {
				t.Fatalf("seed invoice: %v", err)
			}
			svc := testparts.Fill(NewService(store, nil, newMemNumberer()))
			svc.SetCardRefusalReader(refusedCards{inv.ID: tc.lastDecline})
			charger := &ctxCapturingCharger{}
			h := testparts.Fill(&Handler{
				svc:     svc,
				charger: charger,
				paymentSetups: &fakePaymentSetups{setup: domain.CustomerPaymentSetup{
					SetupStatus: domain.PaymentSetupReady, StripeCustomerID: "cus_stripe_1", StripePaymentMethodID: "pm_1",
				}},
				auditLogger: &capturingInvoiceAudit{},
			})

			req := httptest.NewRequest(http.MethodPost, "/v1/invoices/"+inv.ID+"/collect", nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", inv.ID)
			reqCtx := auth.WithTenantID(req.Context(), "t1")
			reqCtx = context.WithValue(reqCtx, chi.RouteCtxKey, rctx)
			rr := httptest.NewRecorder()
			h.collectPayment(rr, req.WithContext(reqCtx))

			if rr.Code != tc.wantCode {
				t.Fatalf("status %d, want %d; body=%s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantCode == http.StatusOK {
				if charger.ctx == nil {
					t.Error("the card was not charged")
				}
				return
			}
			if charger.ctx != nil {
				t.Error("a card the bank refused for good was charged")
			}
			for _, want := range []string{`"code":"card_refused"`, tc.lastDecline, "setup link"} {
				if !bytes.Contains(rr.Body.Bytes(), []byte(want)) {
					t.Errorf("body lacks %q: %s", want, rr.Body.String())
				}
			}
			// The hold was released: the next charge can claim the invoice.
			if hold, err := svc.ClaimManualCollect(ctx, "t1", inv.ID); err != nil || !hold.Held() {
				t.Errorf("claim after the refusal: held %v err %v; the refusal left the charge hold set", hold.Held(), err)
			}
		})
	}
}

// refusedCards is the refused-card lookup (RetryBlockingDeclinesOnDefaultCards) keyed
// by invoice id.
type refusedCards map[string]string

func (r refusedCards) RetryBlockingDecline(_ context.Context, _, invoiceID, _ string) (string, error) {
	return r[invoiceID], nil
}

func (r refusedCards) RetryBlockingDeclinesOnDefaultCards(_ context.Context, _ string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if code, ok := r[id]; ok {
			out[id] = code
		}
	}
	return out, nil
}

// A top-up's failed payment gets the notice its decline calls for, as any
// failed invoice's does: neither a card refused for good nor a bank that wants
// the customer to confirm offers Retry.
func TestTopupFailedPayment_NoticeFollowsTheDecline(t *testing.T) {
	for decline, tc := range map[string]struct {
		code    string
		actions []domain.AttentionAction
	}{
		"authentication_required": {"payment.authentication_required", []domain.AttentionAction{domain.AttentionActionEmailPaymentLink}},
		"lost_card":               {"payment.card_refused", []domain.AttentionAction{domain.AttentionActionUpdatePaymentMethod}},
	} {
		t.Run(decline, func(t *testing.T) {
			ctx := context.Background()
			store := newMemStore()
			inv := unpaidTopup()
			inv.PaymentStatus, inv.LastPaymentError, inv.StripePaymentIntentID = domain.PaymentFailed, "Your card was declined.", "pi_1"
			inv, err := store.Create(ctx, "t1", inv)
			if err != nil {
				t.Fatalf("seed top-up: %v", err)
			}
			svc := testparts.Fill(NewService(store, nil, newMemNumberer()))
			svc.SetCardRefusalReader(refusedCards{inv.ID: decline})
			got, err := svc.Get(ctx, "t1", inv.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Attention == nil || got.Attention.Code != tc.code || !sameActions(actionCodes(got.Attention), tc.actions...) {
				t.Errorf("notice %+v, want %s offering %v", got.Attention, tc.code, tc.actions)
			}
		})
	}
}
