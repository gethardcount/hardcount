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

// stepsBudget limits the steps after the commit of a void or an offline
// payment, which go on when the caller leaves. It is more than three Stripe
// calls at their limit of 92 s, so no call that can still succeed is cut off.
const stepsBudget = 5 * time.Minute

// Finalize issues an operator's draft, dated now. It works out the tax first,
// and then issues the invoice with it in one transaction. When the tax cannot
// be worked out, it returns the reason and the draft is unchanged.
//
// It refuses an unpaid top-up, which only its payment issues.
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
	// The due date needs the invoice's zone. When it cannot be read, refuse,
	// and the operator can finalize again.
	dueLoc, err := s.invoiceZone(ctx, inv)
	if err != nil {
		return domain.Invoice{}, errs.Unavailable("settings_unavailable",
			"could not read the account's time zone to set the due date, so the invoice was not finalized — please retry", err)
	}
	// A draft from an earlier release can have no lines. Issued, it would bill
	// nothing.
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

// logFinalized writes the audit row of a finalize in the same transaction
// (ADR-090). Its error leaves the draft as it was.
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

// afterFinalize records the tax at Stripe Tax and returns the invoice as it is
// now. There is nothing to record without a calculation ID, which the
// providers manual and none do not give.
//
// A failure here does not undo the finalize. RetryPendingTaxCommit records the
// tax later, and when the invoice cannot be read, the row that the finalize
// committed is returned.
//
// invoice.finalized was queued in the finalize's own transaction. So its
// amount_due_cents is before any credit (ADR-116), and it has no
// tax_transaction_id from here.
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

	// Void the invoice and give back the credit applied to it in one
	// transaction. When that fails, the invoice is not voided.
	//
	// The refusal above read the invoice before its lock, and a charge can
	// begin in between. So check again on the locked row, with the charge
	// hold. That must come before the status changes, because the change
	// clears the hold.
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

// voidRefusal says why an invoice cannot be voided, or returns nil: it is paid
// or voided, or PaymentBlocksAction refuses.
func voidRefusal(inv domain.Invoice) error {
	if inv.Status == domain.InvoicePaid {
		return errs.InvalidState("cannot void a paid invoice — refund it in Stripe, which Hardcount records as a credit note, or grant the customer credit")
	}
	if inv.Status == domain.InvoiceVoided {
		return errs.InvalidState("invoice is already voided")
	}
	// An invoice whose payment result is unknown can be voided once its charge
	// hold has ended, which is checked under the lock. It is the way out when
	// Stripe cannot be asked. If Stripe took the money after all, the payment
	// is flagged (payment.received_on_voided_invoice) and must be returned. An
	// unpaid top-up is refused until Stripe answers.
	if b := domain.PaymentBlocksAction(inv, domain.ActionVoid); b.Blocked {
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	return nil
}

// refuseWhileChargeHeld refuses a void or an offline payment because of the
// payment's state. It needs the invoice as read under the lock in tx.
//
// It adds the charge hold to what PaymentBlocksAction checks. A charge that
// has begun writes only the hold at first, and payment_status still says
// pending or failed. Without this check the operator could void or settle an
// invoice while Stripe takes the money (ADR-059).
//
// Only a live hold refuses. A charge that crashed leaves one for at most 5
// minutes after it began (ADR-127).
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

// voidEffectsTx gives back the credit applied to the invoice and writes the
// audit row, in the void's transaction. inv is the row as it was before the
// void, so its status is the one the void changed.
func (s *Service) voidEffectsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) error {
	var reversed domain.CreditReturn
	if inv.CustomerID != "" {
		var rerr error
		reversed, rerr = s.creditReverser.ReverseForInvoiceTx(ctx, tx, tenantID, inv.CustomerID, inv.ID, inv.InvoiceNumber)
		if rerr != nil {
			return rerr
		}
	}
	// Write the amounts of returned credit on the audit row, so that it can be
	// read without the ledger (ADR-090).
	meta := map[string]any{
		"invoice_number":     inv.InvoiceNumber,
		"customer_id":        inv.CustomerID,
		"total_amount_cents": inv.TotalAmountCents,
		"currency":           inv.Currency,
		"status_before":      string(inv.Status),
	}
	if inv.BillingReason == domain.BillingReasonTopup {
		// A voided top-up was withdrawn and has no number. This lets the audit
		// log say so.
		meta["billing_reason"] = string(domain.BillingReasonTopup)
	}
	if reversed.ReturnedCents > 0 {
		meta["credits_reversed_cents"] = reversed.ReturnedCents
	}
	// The part of the returned credit that expired at once, because its grant
	// is past its expiry (ADR-132). It is included in credits_reversed_cents.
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

// AfterVoid does what follows a void that has committed:
//
//   - it expires the invoice's Checkout sessions at Stripe and cancels its
//     PaymentIntent, so that no money comes in;
//   - then it reverses the tax at Stripe Tax.
//
// A failure in either is logged and does not undo the void. Nor does a crash
// lose anything for good. Hardcount's own checkout claims are closed with the
// void, and a Checkout session expires within an hour. A payment that still
// arrives is flagged as paid on a voided invoice (ADR-068).
// RetryPendingTaxReversal reverses the tax later.
func (s *Service) AfterVoid(ctx context.Context, tenantID string, voided domain.Invoice) {
	// The void has committed, so go on when the caller's context ends.
	ctx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	s.collectionStopper.StopCollection(ctx, tenantID, voided)
	// Every reversal of the invoice uses this one reference, so Stripe
	// reverses the tax once. An invoice written off by an earlier release can
	// be voided too, and its tax was not reversed then (ADR-111).
	//
	// The error is ignored because reverseInvoiceTax logs it, and
	// RetryPendingTaxReversal tries again.
	_ = s.reverseInvoiceTax(ctx, tenantID, voided, "inv_taxrev_"+voided.ID)
}

// recordOnUsageInvoice refuses an offline payment on a usage invoice, and says
// how to record the money instead.
const recordOnUsageInvoice = "A usage invoice is paid from the customer's prepaid credit only. " +
	"To take money the customer sent, sell them a top-up whose credit is the amount due, priced so its total with tax is what they sent, and record the payment on the top-up. " +
	"Its credit pays this invoice when you collect payment on it, or at the next billing run."

// RecordOfflinePayment marks an unpaid invoice as paid by money that did not
// come through Stripe, such as a cheque, a bank transfer or cash. It accepts a
// finalized invoice, an unpaid top-up, which the payment issues, and an
// invoice written off by an earlier release.
//
// It refuses:
//
//   - a paid or voided invoice;
//   - an invoice with a live charge hold;
//   - a top-up past its pay window (TopupPayRefusal), or one whose payment
//     result is unknown;
//   - a finalized usage invoice. Only credit pays it, because tax was charged
//     when the credit was bought (ADR-078), and this money would carry no tax.
//     Record it on a top-up instead. A written-off usage invoice is accepted,
//     because its own lines were taxed.
//
// Any other invoice whose payment result is unknown is accepted once its hold
// has ended. If Stripe took a card payment after all, it is flagged as
// payment.duplicate_charge, to refund.
//
// note is the operator's memo, such as "Cheque #1234". It is kept in the audit
// log and not shown to the customer. It may be empty.
//
// After the commit it expires any Checkout page that is still open.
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
	// Refuse a top-up past its pay window, although the money came: its tax
	// calculation may expire before the tax is recorded. The operator
	// withdraws it and records the money on a new top-up.
	if err := s.TopupPayRefusal(ctx, inv); err != nil {
		return domain.Invoice{}, err
	}
	now := s.clock.Now(ctx)
	// Check again under the row's lock, with the charge hold. A charge that
	// began after the read above would otherwise collect the invoice a second
	// time. If that charge has already paid it, MarkPaidOffline refuses.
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
	// The payment is recorded, so go on when the caller's context ends.
	stepsCtx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	// The customer may still have a Checkout page open, and could pay there
	// again. Expire it. If that fails, the page ends within an hour, and a
	// payment there is flagged as a duplicate.
	s.collectionStopper.ExpireCheckoutSessions(stepsCtx, tenantID, updated)
	return updated, nil
}

// logPaymentRecorded writes the audit row of an offline payment in the same
// transaction (ADR-090). Its amount is AmountPaidCents, because AmountDueCents
// is 0 by now.
func (s *Service) logPaymentRecorded(ctx context.Context, tx *sql.Tx, paid domain.Invoice, from domain.InvoiceStatus, note string) error {
	meta := map[string]any{
		"action":                "payment_recorded",
		"customer_id":           paid.CustomerID,
		"amount_cents":          paid.AmountPaidCents,
		"currency":              paid.Currency,
		"recovered_from_status": string(from),
	}
	// The note is free text, and a row in audit_log can never be deleted. So
	// keep at most 500 bytes of it, and say on the row when it was cut.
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
