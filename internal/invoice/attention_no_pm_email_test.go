package invoice

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// spyCustomerReader returns a fixed customer (or an error) and counts lookups,
// so a test can assert the email-presence branch, the read-error fallback, AND
// the lazy-fetch guard (the customer is looked up only for the invoices that
// actually reach the no_payment_method branch, not on every read).
type spyCustomerReader struct {
	cust  domain.Customer
	err   error
	calls int
}

func (s *spyCustomerReader) Get(_ context.Context, _, _ string) (domain.Customer, error) {
	s.calls++
	return s.cust, s.err
}

// GetMany returns the fixed customer under each requested id; one call per
// batch, so calls counts reads, not rows.
func (s *spyCustomerReader) GetMany(_ context.Context, _ string, ids []string) ([]domain.Customer, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	out := make([]domain.Customer, 0, len(ids))
	for _, id := range ids {
		c := s.cust
		c.ID = id
		out = append(out, c)
	}
	return out, nil
}

// readyPMReader is a PaymentMethodReader that reports a ready payment method,
// so a test can drive atc.HasPaymentMethod=true and assert the lazy guard skips
// the customer lookup for has-PM invoices.
type readyPMReader struct{}

func (readyPMReader) PaymentReadyCustomers(_ context.Context, _ string, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func finalizedUnpaidNoPM() domain.Invoice {
	return domain.Invoice{
		ID:                "inv_1",
		TenantID:          "t1",
		CustomerID:        "cus_1",
		Status:            domain.InvoiceFinalized,
		PaymentStatus:     domain.PaymentPending,
		AutoChargePending: true,
	}
}

// The service reads the Stripe key's state for the notices: with a key Stripe
// refused, the no-card notice says so rather than promising a charge.
func TestAttachAttention_RefusedKey(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
	svc.SetCustomerReader(&spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}})
	svc.SetStripeReadiness(&countingStripe{state: domain.StripeKeyRefused})

	inv := svc.attachAttention(ctx, finalizedUnpaidNoPM())
	if inv.Attention == nil || !strings.HasPrefix(inv.Attention.Message, "Stripe refused this mode's API key") {
		t.Fatalf("attention = %+v, want the refused-key no-card notice", inv.Attention)
	}
}

// TestAttachAttention_NoPaymentMethod_EmailVariant pins the real service
// wiring end to end: attachAttention reads the customer's email presence and
// the classifier says what happened to the invoice email — the collector's
// send skips when there's no address, so a fixed "emailed" line would be
// false on exactly those invoices. It also pins the lazy-fetch guard: the
// customer is looked up ONLY for the finalized-unpaid-no-PM invoices that
// reach the branch, so list reads don't pay a customer lookup per row.
func TestAttachAttention_NoPaymentMethod_EmailVariant(t *testing.T) {
	// These services read Stripe as connected, in test mode.
	ctx := postgres.WithLivemode(context.Background(), false)

	t.Run("customer has email -> emailed variant, one lookup", func(t *testing.T) {
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})

		inv := svc.attachAttention(ctx, finalizedUnpaidNoPM())
		if inv.Attention == nil || inv.Attention.Reason != domain.AttentionReasonNoPaymentMethod {
			t.Fatalf("expected no_payment_method attention, got %+v", inv.Attention)
		}
		if !strings.Contains(inv.Attention.Message, "\nThe invoice is emailed to the customer once.") {
			t.Errorf("has-email variant must state the engine's send behavior, got %q", inv.Attention.Message)
		}
		if spy.calls != 1 {
			t.Errorf("expected exactly one customer lookup, got %d", spy.calls)
		}
	})

	t.Run("customer has no email -> no-address variant", func(t *testing.T) {
		spy := &spyCustomerReader{cust: domain.Customer{Email: ""}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})

		inv := svc.attachAttention(ctx, finalizedUnpaidNoPM())
		if inv.Attention == nil {
			t.Fatalf("expected attention")
		}
		assertNoEmailVariant(t, inv.Attention)
	})

	t.Run("customer read errors -> honest undetermined variant (conservative)", func(t *testing.T) {
		// A transient customer-read error leaves CustomerHasEmail false. The
		// banner must NOT claim the invoice was emailed — it renders the same
		// behavior-stated variant that never asserts this customer's email
		// state, so it's correct even though we couldn't determine it.
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}, err: errors.New("db blip")}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})

		inv := svc.attachAttention(ctx, finalizedUnpaidNoPM())
		if spy.calls != 1 {
			t.Fatalf("expected the lookup to be attempted once, got %d", spy.calls)
		}
		assertNoEmailVariant(t, inv.Attention)
	})

	t.Run("email sending not set up -> no-send variant", func(t *testing.T) {
		// The server flag, not the customer: an address on file is no use when
		// nothing can be sent.
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})
		svc.SetInvoiceEmailConfigured(false)

		att := svc.attachAttention(ctx, finalizedUnpaidNoPM()).Attention
		if att == nil || !strings.Contains(att.Message, "\nThis server can't send email, so the invoice was not emailed") {
			t.Fatalf("email-off variant missing, got %+v", att)
		}

		// Control: the same service with email configured says the invoice is sent.
		svc.SetInvoiceEmailConfigured(true)
		att = svc.attachAttention(ctx, finalizedUnpaidNoPM()).Attention
		if att == nil || !strings.Contains(att.Message, "\nThe invoice is emailed to the customer once.") {
			t.Fatalf("configured control lost the sent variant, got %+v", att)
		}
	})

	t.Run("paid invoice -> no customer lookup (lazy guard: status)", func(t *testing.T) {
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})

		inv := finalizedUnpaidNoPM()
		inv.Status = domain.InvoicePaid // terminal: never reaches no_payment_method
		_ = svc.attachAttention(ctx, inv)
		if spy.calls != 0 {
			t.Errorf("a paid invoice must not trigger a customer lookup, got %d", spy.calls)
		}
	})

	t.Run("finalized but not pending -> no customer lookup (lazy guard: payment_status)", func(t *testing.T) {
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})

		inv := finalizedUnpaidNoPM()
		inv.PaymentStatus = domain.PaymentUnknown // in-flight, not the no-PM branch
		_ = svc.attachAttention(ctx, inv)
		if spy.calls != 0 {
			t.Errorf("a non-pending invoice must not trigger a customer lookup, got %d", spy.calls)
		}
	})

	t.Run("has payment method -> no customer lookup (lazy guard: HasPaymentMethod)", func(t *testing.T) {
		spy := &spyCustomerReader{cust: domain.Customer{Email: "ops@acme.test"}}
		svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer()))
		svc.SetCustomerReader(spy)
		svc.SetStripeReadiness(&countingStripe{})
		svc.SetPaymentMethodReader(readyPMReader{}) // customer has a ready PM

		_ = svc.attachAttention(ctx, finalizedUnpaidNoPM())
		if spy.calls != 0 {
			t.Errorf("a has-PM invoice must not trigger a customer email lookup, got %d", spy.calls)
		}
	})
}

// assertNoEmailVariant checks the no-email/undetermined no_payment_method
// banner: it states the conditional engine behavior instead of this
// customer's email state.
func assertNoEmailVariant(t *testing.T, att *domain.Attention) {
	t.Helper()
	if att == nil || att.Reason != domain.AttentionReasonNoPaymentMethod {
		t.Fatalf("expected no_payment_method attention, got %+v", att)
	}
	if !strings.Contains(att.Message, "\nThe invoice is emailed only to customers with an email address") {
		t.Errorf("no-email variant must state the conditional engine behavior, got %q", att.Message)
	}
}
