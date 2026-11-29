package creditnote

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestCreate_InFlightPaymentGate pins the Part-A gate: an OPERATOR credit note
// must not reduce amount_due while the invoice's payment is in flight
// (processing/unknown) — else MarkPaid at settle records amount_paid off the
// lowered amount_due, under-sizing the refund cap (invoice/postgres.go KNOWN
// EDGE).
func TestCreate_InFlightPaymentGate(t *testing.T) {
	ctx := context.Background()
	line := []CreditLineInput{{Description: "adj", Quantity: 1, UnitAmountCents: 1000}}
	mk := func(id string, ps domain.InvoicePaymentStatus, st domain.InvoiceStatus) domain.Invoice {
		return domain.Invoice{
			ID: id, TenantID: "t1", CustomerID: "cus_1",
			Status: st, PaymentStatus: ps, Currency: "USD",
			TotalAmountCents: 10000, AmountDueCents: 10000,
		}
	}
	newSvc := func(inv domain.Invoice) (*Service, *memStore, *memInvoiceReader) {
		store := newMemStore()
		reader := &memInvoiceReader{invoices: map[string]domain.Invoice{inv.ID: inv}}
		s := NewService(store, reader, nil)
		s.SetNumberGenerator(&fakeCNNumbers{})
		return s, store, reader
	}

	t.Run("operator CN on a processing invoice is rejected (InvalidState→409)", func(t *testing.T) {
		s, store, _ := newSvc(mk("inv_proc", domain.PaymentProcessing, domain.InvoiceFinalized))
		_, err := s.Create(ctx, "t1", CreateInput{InvoiceID: "inv_proc", Reason: "downgrade", Lines: line})
		if !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("want ErrInvalidState (→409) for an in-flight payment, got %v", err)
		}
		if len(store.notes) != 0 {
			t.Errorf("no credit note should be created when gated, got %d", len(store.notes))
		}
	})

	t.Run("operator CN on an unknown-payment invoice is rejected", func(t *testing.T) {
		s, _, _ := newSvc(mk("inv_unk", domain.PaymentUnknown, domain.InvoiceFinalized))
		_, err := s.Create(ctx, "t1", CreateInput{InvoiceID: "inv_unk", Reason: "downgrade", Lines: line})
		if !errors.Is(err, errs.ErrInvalidState) {
			t.Errorf("ambiguous (unknown) outcome is in-flight too; want ErrInvalidState, got %v", err)
		}
	})

	t.Run("operator CN on a not-in-flight (pending) finalized invoice is allowed", func(t *testing.T) {
		s, _, _ := newSvc(mk("inv_pend", domain.PaymentPending, domain.InvoiceFinalized))
		if _, err := s.Create(ctx, "t1", CreateInput{InvoiceID: "inv_pend", Reason: "downgrade", Lines: line}); err != nil {
			t.Errorf("pending = no charge in flight; CN must be allowed, got %v", err)
		}
	})

	t.Run("operator CN on a PAID invoice is allowed (refund branch never reduces amount_due)", func(t *testing.T) {
		s, _, _ := newSvc(mk("inv_paid", domain.PaymentSucceeded, domain.InvoicePaid))
		if _, err := s.Create(ctx, "t1", CreateInput{InvoiceID: "inv_paid", Reason: "refund", Lines: line}); err != nil {
			t.Errorf("paid invoice CN must be allowed, got %v", err)
		}
	})
}

// TestOperatorDraft_InFlightHoldUntilSettleCycle proves the in-flight arm of
// the issue hold (ADR-059) end to end: an operator's draft whose invoice's
// charge went in flight after the draft was created is held by Issue (it stays
// a draft, amount_due untouched), and once the charge settles a second Issue
// takes the right channel — credit when the invoice settled PAID, amount_due
// reduction when it settled FAILED — or voids the draft when the invoice was
// voided instead (the orphan arm).
func TestOperatorDraft_InFlightHoldUntilSettleCycle(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)

	setup := func() (*Service, *memInvoiceReader) {
		store := newMemStore()
		reader := &memInvoiceReader{invoices: map[string]domain.Invoice{
			"inv_1": {
				ID: "inv_1", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, Currency: "USD",
				TotalAmountCents: 10000, AmountDueCents: 10000,
			},
		}}
		s := NewService(store, reader, nil)
		s.SetNumberGenerator(&fakeCNNumbers{})
		return s, reader
	}

	// The operator drafts the note while no charge is in flight; then a charge
	// starts, and the operator's Issue is held.
	draftThenCharge := func(s *Service, reader *memInvoiceReader) domain.CreditNote {
		cn, err := s.Create(ctx, "t1", CreateInput{
			InvoiceID: "inv_1", Reason: "order_change",
			Lines: []CreditLineInput{{Description: "over-billed seat", Quantity: 1, UnitAmountCents: 4000}},
		})
		if err != nil {
			t.Fatalf("operator draft: %v", err)
		}
		if cn.Status != domain.CreditNoteDraft {
			t.Fatalf("operator draft: status=%q, want draft", cn.Status)
		}
		inv := reader.invoices["inv_1"]
		inv.PaymentStatus = domain.PaymentProcessing
		reader.invoices["inv_1"] = inv
		held, err := s.Issue(ctx, "t1", cn.ID)
		if err != nil {
			t.Fatalf("Issue while the charge is in flight: %v", err)
		}
		if held.Status != domain.CreditNoteDraft {
			t.Fatalf("Issue while the charge is in flight: status=%q, want draft (held)", held.Status)
		}
		if due := reader.invoices["inv_1"].AmountDueCents; due != 10000 {
			t.Fatalf("amount_due must be untouched while in flight; got %d, want 10000", due)
		}
		return cn
	}

	t.Run("invoice settles PAID → Issue credits the balance, amount_due stays full", func(t *testing.T) {
		s, reader := setup()
		draft := draftThenCharge(s, reader)

		// The invoice settles PAID (MarkPaid would set succeeded + amount_paid=full).
		inv := reader.invoices["inv_1"]
		inv.PaymentStatus = domain.PaymentSucceeded
		inv.Status = domain.InvoicePaid
		reader.invoices["inv_1"] = inv

		got, err := s.Issue(ctx, "t1", draft.ID)
		if err != nil {
			t.Fatalf("Issue after settle PAID: %v", err)
		}
		if got.Status != domain.CreditNoteIssued {
			t.Errorf("status after settle: got %q, want issued", got.Status)
		}
		// Paid branch credits the customer — it must NOT reduce amount_due.
		if due := reader.invoices["inv_1"].AmountDueCents; due != 10000 {
			t.Errorf("a note on a paid invoice must credit (not reduce amount_due); amount_due=%d, want 10000", due)
		}
	})

	t.Run("invoice settles FAILED → Issue reduces amount_due", func(t *testing.T) {
		s, reader := setup()
		draft := draftThenCharge(s, reader)

		inv := reader.invoices["inv_1"]
		inv.PaymentStatus = domain.PaymentFailed
		reader.invoices["inv_1"] = inv

		got, err := s.Issue(ctx, "t1", draft.ID)
		if err != nil {
			t.Fatalf("Issue after settle FAILED: %v", err)
		}
		if got.Status != domain.CreditNoteIssued {
			t.Errorf("status: got %q, want issued", got.Status)
		}
		if due := reader.invoices["inv_1"].AmountDueCents; due != 6000 {
			t.Errorf("a note on an unpaid invoice must reduce amount_due; got %d, want 6000 (10000-4000)", due)
		}
	})

	t.Run("invoice VOIDED before settle → Issue voids the orphan draft, never applies", func(t *testing.T) {
		s, reader := setup()
		draft := draftThenCharge(s, reader)

		inv := reader.invoices["inv_1"]
		inv.Status = domain.InvoiceVoided
		inv.PaymentStatus = domain.PaymentFailed
		reader.invoices["inv_1"] = inv

		// Issue's orphan guard voids the draft instead of re-reversing tax the
		// void already handled.
		got, err := s.Issue(ctx, "t1", draft.ID)
		if err != nil {
			t.Fatalf("orphan handling should not error; got %v", err)
		}
		if got.Status != domain.CreditNoteVoided {
			t.Errorf("orphaned draft (voided invoice) must be voided; got %q", got.Status)
		}
		if due := reader.invoices["inv_1"].AmountDueCents; due != 10000 {
			t.Errorf("orphan must not apply to amount_due; got %d, want 10000", due)
		}
	})
}
