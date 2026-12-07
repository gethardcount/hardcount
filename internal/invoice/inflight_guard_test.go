package invoice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// TestInFlightGuards pins the in-flight payment guards on the two operator
// paths that settle what is owed (Void, RecordOfflinePayment). A processing
// payment may still succeed, so both reject with ErrInvalidState (→409). An
// unknown one is allowed: the exits for a charge Stripe cannot be asked
// about (ADR-137). This fake has no charge hold; the live-hold refusal is
// pinned against Postgres in charge_hold_guard_integration_test.go.
func TestInFlightGuards(t *testing.T) {
	ctx := context.Background()

	// finalized builds a finalized invoice and forces its payment_status.
	finalized := func(ps domain.InvoicePaymentStatus) (*Service, string) {
		store := newMemStore()
		svc := NewService(store, nil, newMemNumberer())
		svc.SetTaxReverser(&fakeTaxReverser{})
		inv, err := svc.Create(ctx, "t1", CreateInput{
			CustomerID: "c", SubscriptionID: "s",
			BillingPeriodStart: time.Now(), BillingPeriodEnd: time.Now().AddDate(0, 1, 0),
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := svc.Finalize(ctx, "t1", inv.ID); err != nil {
			t.Fatalf("finalize: %v", err)
		}
		cur := store.invoices[inv.ID]
		cur.PaymentStatus = ps
		store.invoices[inv.ID] = cur
		return svc, inv.ID
	}

	t.Run("Void rejected when processing", func(t *testing.T) {
		svc, id := finalized(domain.PaymentProcessing)
		if _, err := svc.Void(ctx, "t1", id); !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("want ErrInvalidState (→409), got %v", err)
		}
	})
	t.Run("RecordOfflinePayment rejected when processing", func(t *testing.T) {
		svc, id := finalized(domain.PaymentProcessing)
		if _, err := svc.RecordOfflinePayment(ctx, "t1", id, "Cheque #1"); !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("want ErrInvalidState, got %v", err)
		}
	})

	for _, ps := range []domain.InvoicePaymentStatus{domain.PaymentPending, domain.PaymentFailed, domain.PaymentUnknown} {
		t.Run("Void allowed when "+string(ps), func(t *testing.T) {
			svc, id := finalized(ps)
			if _, err := svc.Void(ctx, "t1", id); err != nil {
				t.Fatalf("Void on %s should be allowed, got %v", ps, err)
			}
		})
		t.Run("RecordOfflinePayment allowed when "+string(ps), func(t *testing.T) {
			svc, id := finalized(ps)
			if _, err := svc.RecordOfflinePayment(ctx, "t1", id, "Wire"); err != nil {
				t.Fatalf("RecordOfflinePayment on %s should be allowed, got %v", ps, err)
			}
		})
	}

	// Guard precedence: the in-flight check sits BEFORE reverseInvoiceTax, so a
	// blocked Void must NOT have fired a tax reversal.
	t.Run("blocked Void does not reverse tax", func(t *testing.T) {
		store := newMemStore()
		svc := NewService(store, nil, newMemNumberer())
		rev := &fakeTaxReverser{}
		svc.SetTaxReverser(rev)
		inv, _ := svc.Create(ctx, "t1", CreateInput{
			CustomerID: "c", SubscriptionID: "s",
			BillingPeriodStart: time.Now(), BillingPeriodEnd: time.Now().AddDate(0, 1, 0),
		})
		if _, err := svc.Finalize(ctx, "t1", inv.ID); err != nil {
			t.Fatalf("finalize: %v", err)
		}
		cur := store.invoices[inv.ID]
		cur.PaymentStatus = domain.PaymentProcessing
		cur.TaxTransactionID = "txn_1"
		store.invoices[inv.ID] = cur
		if _, err := svc.Void(ctx, "t1", inv.ID); !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("want ErrInvalidState, got %v", err)
		}
		if len(rev.calls) != 0 {
			t.Errorf("tax reversal must not fire on an in-flight blocked void; got %d calls", len(rev.calls))
		}
	})
}
