package invoice

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// An operator's three actions on an invoice: finalize, void and record an offline payment.

// stepsBudget bounds the steps after a commit that run on a context their
// caller cannot cancel: an offline payment's and a void's.
// It is above three Stripe calls at their limit (3 × 92s), so a
// call that can still succeed is not cut.
const stepsBudget = 5 * time.Minute

// Finalize issues an operator's draft (POST /v1/invoices/{id}/finalize), dated
// now. It works the tax out first, as Stripe does at finalize, then issues the
// invoice with its tax in one transaction (the store's Finalize). When the tax
// cannot be worked out, it answers with the reason and the draft is unchanged.
//
// It refuses an unpaid top-up, which is a draft too: only its payment issues
// it.
func (s *Service) Finalize(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.UnpaidTopup() {
		return domain.Invoice{}, errTopupFinalize()
	}
	if inv.Status != domain.InvoiceDraft {
		return domain.Invoice{}, errNotADraft(inv.Status)
	}
	// The due date is worked out in the invoice's zone. A draft with no zone
	// whose tenant's zone cannot be read is refused, and can be finalized
	// again, instead of being due on a UTC calendar.
	dueLoc, err := s.invoiceZone(ctx, inv)
	if err != nil {
		return domain.Invoice{}, errs.Unavailable("settings_unavailable",
			"could not read the account's time zone to set the due date, so the invoice was not finalized — please retry", err)
	}
	// A draft from an earlier release can have no lines. Issued, it would be an
	// invoice for nothing that no one can pay.
	lines, err := s.store.ListLineItems(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("read lines at finalize: %w", err)
	}
	if len(lines) == 0 {
		return domain.Invoice{}, errs.InvalidState("This draft has no lines, so there is nothing to bill. Void it, and create a new invoice with its lines.")
	}
	issuedAt := s.clock.Now(ctx)
	t, err := s.invoiceTaxer.TaxInvoice(ctx, tenantID, inv, lines)
	if err != nil {
		return domain.Invoice{}, err
	}
	in := FinalizeInput{IssuedAt: issuedAt, DueAt: domain.AddDaysIn(issuedAt, inv.NetPaymentTermDays, dueLoc), Tax: t}
	finalized, err := s.store.Finalize(ctx, tenantID, id, in, func(tx *sql.Tx, finalized domain.Invoice) error {
		return s.logFinalized(ctx, tx, finalized)
	})
	if err != nil {
		return domain.Invoice{}, err
	}
	return s.afterFinalize(ctx, tenantID, finalized), nil
}

// logFinalized writes the finalize audit row on the finalize's transaction
// (ADR-090), so an invoice is never finalized without it: its error leaves the
// draft as it was. The actor comes from ctx.
func (s *Service) logFinalized(ctx context.Context, tx *sql.Tx, finalized domain.Invoice) error {
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionFinalize,
		ResourceType:  "invoice",
		ResourceID:    finalized.ID,
		ResourceLabel: finalized.InvoiceNumber,
		Metadata: map[string]any{
			"invoice_number":     finalized.InvoiceNumber,
			"customer_id":        finalized.CustomerID,
			"total_amount_cents": finalized.TotalAmountCents,
			"currency":           finalized.Currency,
		},
	}); err != nil {
		return fmt.Errorf("write the finalize audit row: %w", err)
	}
	return nil
}

// afterFinalize runs a finalize's steps after its commit and returns the
// invoice as it is now, as GET /v1/invoices/{id} shows it.
//
// The finalize transaction gave the invoice its hosted-page token and queued
// invoice.finalized with the row it committed (the store's finalizedTx), so a
// crash from here on loses neither. The event comes before the collector
// applies credit (ADR-116), so its amount_due_cents is before that credit,
// and before the tax commit, so it carries no tax_transaction_id recorded
// here.
//
// The tax is then recorded at Stripe Tax (CommitTax), unless there is nothing
// to record: the manual and none providers give no calculation id, and an
// invoice that names its tax transaction is already recorded. A failed commit
// does not undo the finalize: RetryPendingTaxCommit commits it later.
//
// If the final read fails, the row the finalize committed is returned: the
// finalize stands.
func (s *Service) afterFinalize(ctx context.Context, tenantID string, finalized domain.Invoice) domain.Invoice {
	if finalized.TaxCalculationID != "" && finalized.TaxTransactionID == "" {
		if err := s.taxCommitter.CommitTax(ctx, tenantID, finalized.ID, finalized.TaxCalculationID); err != nil {
			slog.WarnContext(ctx, "invoice: tax commit failed at finalize",
				"error", err, "tenant_id", tenantID, "invoice_id", finalized.ID,
				"tax_provider", finalized.TaxProvider, "calculation_id", finalized.TaxCalculationID)
		}
	}
	current, err := s.store.Get(ctx, tenantID, finalized.ID)
	if err != nil {
		slog.WarnContext(ctx, "invoice: read after finalize failed; returning the row the finalize committed",
			"error", err, "tenant_id", tenantID, "invoice_id", finalized.ID)
		return finalized
	}
	return current
}

func (s *Service) Void(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := voidRefusal(inv); err != nil {
		return domain.Invoice{}, err
	}

	// Atomic: flip status to voided AND reverse the consumed customer credits
	// (credits applied to this invoice reduce amount_due without touching the
	// ledger balance; voiding must hand them back) in ONE transaction. A
	// reversal failure rolls the void back, so an invoice is never voided with
	// the customer's credit still used up.
	//
	// The refusal above ran on a copy read before the row lock; a charge can
	// claim the invoice between that read and this write (#975), so it runs
	// again on the locked row, with the charge hold. It runs in check, before
	// the flip: the flip clears the hold, and a refusal read after it would
	// let a void through under a live hold.
	check := func(tx *sql.Tx, locked domain.Invoice) error {
		if err := voidRefusal(locked); err != nil {
			return err
		}
		return s.refuseWhileChargeHeld(ctx, tx, locked, domain.ActionVoid)
	}
	effects := func(tx *sql.Tx, locked domain.Invoice) error {
		return s.voidEffectsTx(ctx, tx, tenantID, locked)
	}
	voided, err := s.store.Void(ctx, tenantID, id, check, effects)
	if err != nil {
		return domain.Invoice{}, err
	}
	s.AfterVoid(ctx, tenantID, voided)
	return voided, nil
}

// voidRefusal is Void's state machine: paid and voided invoices cannot be
// voided, and neither can one whose charge is in flight.
func voidRefusal(inv domain.Invoice) error {
	if inv.Status == domain.InvoicePaid {
		return errs.InvalidState("cannot void a paid invoice — refund it in Stripe, which Hardcount records as a credit note, or grant the customer credit")
	}
	if inv.Status == domain.InvoiceVoided {
		return errs.InvalidState("invoice is already voided")
	}
	// An invoice whose payment is unknown can be voided once its charge hold
	// has ended (the live hold is checked under the row lock): it is the exit
	// for a charge Stripe cannot be asked about. A payment Stripe took after all is flagged
	// (payment.received_on_voided_invoice) and owed back. An unpaid top-up is
	// refused until Stripe answers (PaymentBlocksAction). Checked before any
	// tax reversal can fire.
	if b := domain.PaymentBlocksAction(inv, domain.ActionVoid); b.Blocked {
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	return nil
}

// refuseWhileChargeHeld is the payment-state refusal for void and offline
// payment, run on the row read under the row lock in tx. Beyond
// PaymentBlocksAction it refuses while a charge holds the invoice: a charge
// between its claim and its outcome leaves payment_status 'pending' or
// 'failed' and writes only the hold, so without this both actions went
// through while Stripe could be taking the money — a charge then succeeding
// on a voided invoice, or a customer paying twice after an offline payment
// (#975, ADR-059 amendment).
//
// Only a live hold refuses (domain.PaymentBlocksActionHeld). After a charge
// that crashed before confirming, or could not end its attempt, an operator
// waits until its hold ends, at most 5 minutes after the claim (ADR-127).
func (s *Service) refuseWhileChargeHeld(ctx context.Context, tx *sql.Tx, locked domain.Invoice, action domain.InvoiceAction) error {
	state, err := s.store.ChargeHoldStateTx(ctx, tx, locked.ID)
	if err != nil {
		return err
	}
	if b := domain.PaymentBlocksActionHeld(locked, action, state); b.Blocked {
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	return nil
}

// voidEffectsTx is the in-tx half of Void: hand back the consumed customer
// credits and write the audit row, both on the void's transaction. inv is the
// row as locked before the void, so its status is the one the void moved
// from.
func (s *Service) voidEffectsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) error {
	var reversed domain.CreditReturn
	if inv.CustomerID != "" {
		var rerr error
		reversed, rerr = s.creditReverser.ReverseForInvoiceTx(ctx, tx, tenantID, inv.CustomerID, inv.ID, inv.InvoiceNumber)
		if rerr != nil {
			return rerr
		}
	}
	// ADR-090 in-tx emission — one canonical void row. The reversal amounts
	// ride the row so the ledger effects of the void are readable without
	// cross-referencing the ledger.
	meta := map[string]any{
		"invoice_number":     inv.InvoiceNumber,
		"customer_id":        inv.CustomerID,
		"total_amount_cents": inv.TotalAmountCents,
		"currency":           inv.Currency,
		"status_before":      string(inv.Status),
	}
	if inv.BillingReason == domain.BillingReasonTopup {
		// A voided top-up was withdrawn unpaid, and has no number: the
		// audit log reads the row as withdrawing a top-up.
		meta["billing_reason"] = string(domain.BillingReasonTopup)
	}
	if reversed.ReturnedCents > 0 {
		meta["credits_reversed_cents"] = reversed.ReturnedCents
	}
	// ADR-132: of the credit handed back, what expired at once (its
	// grant was past expiry). It is inside credits_reversed_cents.
	if reversed.ExpiredOnReturnCents > 0 {
		meta["expired_on_return_cents"] = reversed.ExpiredOnReturnCents
	}
	if auditErr := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionVoid,
		ResourceType:  "invoice",
		ResourceID:    inv.ID,
		ResourceLabel: inv.InvoiceNumber,
		Metadata:      meta,
	}); auditErr != nil {
		return fmt.Errorf("audit emission: %w", auditErr)
	}
	return nil
}

// AfterVoid runs a committed void's post-commit legs. Void calls it once its
// transaction commits.
//
// invoice.voided is not one of these legs: the void's own transaction
// queued it, with the row the void committed (the store's Void), so it
// commits with the void. In order:
//  1. Stop collection at Stripe: expire the invoice's live Checkout
//     sessions, then cancel its PaymentIntent. Money first.
//  2. Reverse the upstream tax. It stamps tax_reversed_at, which the event
//     queued before it does not carry.
//
// Each leg is best-effort, and a crash before one loses nothing durable:
// the void's own transaction closed Hardcount's checkout claims, a Checkout
// session expires within an hour at Stripe, and a payment that still lands
// raises the paid-on-voided anomaly (ADR-068); RetryPendingTaxReversal
// re-drives the reversal (tax_reversed_at stays NULL).
func (s *Service) AfterVoid(ctx context.Context, tenantID string, voided domain.Invoice) {
	// The void has committed, so the legs run on when the caller's context
	// ends (an API timeout, a client disconnect).
	ctx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	s.collectionStopper.StopCollection(ctx, tenantID, voided)
	// Invoice-stable reversal reference (inv_taxrev_<id>): every reversal of
	// the invoice uses it, so a retry dedups at Stripe (same reference and
	// idempotency key) and the tax is reversed exactly once. Void also takes
	// an invoice written off before write-offs were removed, whose tax a
	// write-off never reversed (ADR-111).
	// Best-effort post-commit: a failure here is logged ERROR and recovered by
	// RetryPendingTaxReversal, so the return is deliberately ignored.
	_ = s.reverseInvoiceTax(ctx, tenantID, voided, "inv_taxrev_"+voided.ID)
}

// recordOnUsageInvoice is RecordOfflinePayment's refusal on a usage invoice
// still being collected, with the way to record the money instead.
const recordOnUsageInvoice = "A usage invoice is paid from the customer's prepaid credit only. " +
	"To take money the customer sent, sell them a top-up whose credit is the amount due, priced so its total with tax is what they sent, and record the payment on the top-up. " +
	"Its credit pays this invoice when you collect payment on it, or at the next billing run."

// RecordOfflinePayment is the operator-driven Stripe-parity offline-
// recovery path. Lets the operator mark an unpaid invoice as paid
// without going through a PaymentIntent — for cheque, wire, cash,
// or any out-of-band collection. Mirrors Stripe's "Pay outside of
// Stripe" / paid_out_of_band=true affordance.
//
// Allowed source states: finalized; an unpaid top-up, a draft that the
// payment recorded here issues; and uncollectible (an invoice written off
// before write-offs were removed, whose customer paid after all).
//
// It rejects a paid or voided invoice, one a charge holds, a top-up past its
// pay window (TopupPayRefusal) and a finalized usage invoice. Only credit
// pays a usage invoice still being collected: the tax was charged when the
// credit was bought (ADR-078's 2026-12-09 amendment), so money recorded on
// it would carry no tax. Money the customer sent is recorded on a top-up
// instead. A written-off usage invoice is accepted: its own lines were taxed.
//
// An invoice whose payment is 'unknown' is allowed once its hold has ended,
// for a customer who paid another way; an unpaid top-up is refused until
// Stripe answers. A card payment Stripe took after all is flagged as
// payment.duplicate_charge, to refund.
//
// note is a short operator memo persisted in the audit metadata
// (e.g. "Cheque #1234", "Wire 2026-05-20"). Not surfaced in
// customer-facing payloads. Empty string is permitted.
//
// After the commit it expires any Checkout page still open for it.
func (s *Service) RecordOfflinePayment(ctx context.Context, tenantID, id, note string) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	switch inv.Status {
	case domain.InvoicePaid:
		return domain.Invoice{}, errs.InvalidState("invoice is already paid")
	case domain.InvoiceVoided:
		return domain.Invoice{}, errs.InvalidState("cannot record payment on a voided invoice")
	case domain.InvoiceDraft:
		// An unpaid top-up is issued by the payment it records.
		if !inv.UnpaidTopup() {
			return domain.Invoice{}, errs.InvalidState("finalize the invoice before recording a payment")
		}
	case domain.InvoiceFinalized:
		if inv.PaidFromCreditOnly() {
			return domain.Invoice{}, errs.InvalidState(recordOnUsageInvoice).WithCode(domain.PaidFromCreditCode)
		}
	}
	if b := domain.PaymentBlocksAction(inv, domain.ActionRecordOfflinePayment); b.Blocked {
		return domain.Invoice{}, errs.InvalidState(b.Message).WithCode(b.Code)
	}
	// Refuse a top-up past its pay window. It is the one payment this method
	// refuses to record though the money came, against the rule below: its
	// tax calculation may end before the tax is reported. The operator
	// withdraws it and records the money on a top-up sold in its place.
	if err := s.TopupPayRefusal(ctx, inv); err != nil {
		return domain.Invoice{}, err
	}
	now := s.clock.Now(ctx)
	// MarkPaidOffline leaves the invoice as a card payment would, so reports
	// and the customer balance treat both alike, and marks it
	// paid_out_of_band, with no PaymentIntent: nothing was charged at Stripe,
	// so there is no card to refund.
	//
	// The payment refusal runs again under MarkPaidOffline's row lock, with
	// the charge hold: a charge claimed after the read above would otherwise
	// collect the same invoice a second time. When that charge has already
	// settled, MarkPaidOffline refuses the payment as already paid.
	updated, err := s.store.MarkPaidOffline(ctx, tenantID, id, now,
		func(tx *sql.Tx, locked domain.Invoice) error {
			return s.refuseWhileChargeHeld(ctx, tx, locked, domain.ActionRecordOfflinePayment)
		},
		func(tx *sql.Tx, paid domain.Invoice) error {
			return s.logPaymentRecorded(ctx, tx, paid, inv.Status, note)
		})
	if err != nil {
		return domain.Invoice{}, err
	}
	// The steps after the commit run on a context the caller cannot cancel:
	// the payment is recorded whatever happens to the request.
	stepsCtx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	// The customer may still have a Checkout page open for this invoice, and
	// Stripe would take a second payment through it. Expire it. A failed
	// expiry leaves the page until it ends (at most an hour); a payment
	// through it raises the duplicate-charge alarm.
	s.collectionStopper.ExpireCheckoutSessions(stepsCtx, tenantID, updated)
	return updated, nil
}

// logPaymentRecorded writes the audit row of a recorded payment on the
// payment's transaction (ADR-090): the payment and its row commit or roll
// back together. amount_cents is what the paid flip booked, AmountPaidCents;
// AmountDueCents is 0 by then.
func (s *Service) logPaymentRecorded(ctx context.Context, tx *sql.Tx, paid domain.Invoice, from domain.InvoiceStatus, note string) error {
	meta := map[string]any{
		"action":                "payment_recorded",
		"customer_id":           paid.CustomerID,
		"amount_cents":          paid.AmountPaidCents,
		"currency":              paid.Currency,
		"recovered_from_status": string(from),
	}
	// The operator's note is free text, and audit_log is append-only (0150
	// revoked DELETE from the runtime role): a note cannot be redacted later.
	// It is cut to 500 bytes, enough for "cheque #1234, received 12 May", and
	// the row says when it was cut.
	if note != "" {
		const maxNote = 500
		meta["note"] = errs.Clip(note, maxNote)
		if len(note) > maxNote {
			meta["note_truncated"] = true
		}
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionUpdate,
		ResourceType:  "invoice",
		ResourceID:    paid.ID,
		ResourceLabel: paid.InvoiceNumber,
		Metadata:      meta,
	}); err != nil {
		return fmt.Errorf("write the payment_recorded audit row: %w", err)
	}
	return nil
}
