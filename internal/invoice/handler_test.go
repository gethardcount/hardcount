package invoice

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TestRenderChargeAttempts locks the ADR-103 single-source rule: payment
// rows come from charge attempts alone, with one suppression — a succeeded
// attempt defers to the "Invoice paid" lifecycle row, which is the superset
// (credits / offline / $0 pay an invoice with no charge).
func TestRenderChargeAttempts(t *testing.T) {
	wallT := time.Date(2026, 7, 28, 14, 12, 0, 0, time.UTC)
	effT := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	count := func(evts []TimelineEvent, src string) int {
		n := 0
		for _, e := range evts {
			if e.Source == src {
				n++
			}
		}
		return n
	}

	// A failed attempt renders at the instant its action decided
	// (effective_at), not when it was written.
	failed := domain.InvoiceChargeAttempt{
		StripePaymentIntentID: "pi_2", Outcome: domain.ChargeAttemptFailed,
		ProviderReason: "Your card was declined.", AmountCents: 440, OccurredAt: wallT, EffectiveAt: effT,
	}
	out := renderChargeAttempts(nil, []domain.InvoiceChargeAttempt{failed}, domain.Invoice{})
	if count(out, "payment") != 1 {
		t.Fatalf("a failed attempt must render: %+v", out)
	}
	if !out[0].sortAt.Equal(effT) {
		t.Fatalf("an attempt must render at its effective_at %v, got %v", effT, out[0].sortAt)
	}

	// Succeeded: deferred on a paid invoice, rendered on an unpaid one.
	paidAt := wallT
	succ := domain.InvoiceChargeAttempt{StripePaymentIntentID: "pi_4", Outcome: domain.ChargeAttemptSucceeded, OccurredAt: wallT}
	out = renderChargeAttempts(nil, []domain.InvoiceChargeAttempt{succ}, domain.Invoice{PaidAt: &paidAt, StripePaymentIntentID: "pi_4"})
	if count(out, "payment") != 0 {
		t.Fatalf("succeeded+paid must defer to the lifecycle row: %+v", out)
	}
	out = renderChargeAttempts(nil, []domain.InvoiceChargeAttempt{succ}, domain.Invoice{})
	if count(out, "payment") != 1 || out[0].Line.Title != "Payment succeeded" {
		t.Fatalf("succeeded+unpaid is an anomaly and must render: %+v", out)
	}
	// A payment on a voided invoice: its refund notice owns it.
	out = renderChargeAttempts(nil, []domain.InvoiceChargeAttempt{succ}, domain.Invoice{Status: domain.InvoiceVoided})
	if count(out, "payment") != 0 {
		t.Fatalf("succeeded+voided must not render: %+v", out)
	}

	// Pending never renders — the attention banner owns in-flight.
	out = renderChargeAttempts(nil,
		[]domain.InvoiceChargeAttempt{{StripePaymentIntentID: "pi_5", Outcome: domain.ChargeAttemptPending, OccurredAt: wallT}}, domain.Invoice{})
	if len(out) != 0 {
		t.Fatalf("pending must not render: %+v", out)
	}
}
