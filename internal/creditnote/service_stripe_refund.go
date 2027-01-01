package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Refunds made in Stripe outside Hardcount (ADR-134).
//
// When an operator refunds a Hardcount payment in the Stripe dashboard,
// Hardcount's records, the customer's documents and Stripe Tax still say the
// invoice was paid in full. RecordStripeRefund records such a refund. It
// issues a credit note whose card refund is that refund, when it is plainly a
// refund of the invoice's own payment. Otherwise it flags the refund for the
// operator.
//
// The rule for every write to invoice_stripe_refunds except Dismiss: lock the
// refund's invoice row FOR NO KEY UPDATE, then read the refund's row on the
// same transaction, and use only what that read returned. An earlier read may
// only find the invoice, because a refund's invoice_id never changes. Next
// take the invoice's credit-note lock, as every writer of its notes does;
// refundBlockedByStripeRefund reads the refunds under it.
//
// DismissStripeRefund needs no invoice lock. It is one update that applies
// only while the refund is flagged needs_review, and no other writer treats a
// dismissed refund differently from a flagged one. It changes no key column,
// so it never waits for an invoice row and cannot deadlock with the others.

// PaymentIntentInvoiceFinder finds the invoice a Stripe PaymentIntent paid or
// was charged for, or returns errs.ErrNotFound. *invoice.PostgresStore
// implements it.
type PaymentIntentInvoiceFinder interface {
	InvoiceForPaymentIntentTx(ctx context.Context, tx *sql.Tx, paymentIntentID string) (string, error)
}

// OutboxEnqueuer queues an outgoing webhook event on the caller's tx
// (ADR-040). *webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// RefundReader reads one refund from Stripe. When an operator names a refund
// to record, this shows that it exists, is of this invoice's payment, and was
// not made by Hardcount.
type RefundReader interface {
	ReadRefund(ctx context.Context, refundID string) (domain.StripeRefundFacts, error)
}

// SetStripeRefundRecording sets what RecordStripeRefund needs: the search for
// a payment's invoice, and the outbox for payment.refunded_in_stripe.
func (s *Service) SetStripeRefundRecording(invoices PaymentIntentInvoiceFinder, outbox OutboxEnqueuer) {
	s.piInvoices, s.outbox = invoices, outbox
}

// SetRefundReader sets what reads a refund from Stripe, for the operator's
// create and attach.
func (s *Service) SetRefundReader(r RefundReader) { s.refundReader = r }

// errRefundInvoiceNotPaidYet makes Stripe deliver a refund event again. The
// invoice is not marked paid yet and the refund is young, so the payment's own
// event may still be on its way, as when a hosted-page payment is refunded at
// once.
var errRefundInvoiceNotPaidYet = errors.New("refund of a payment on an invoice not paid yet; the payment may not be recorded yet")

// RecordStripeRefund records what one refund webhook says about a refund that
// Hardcount did not make (it has no hardcount_cn_id). In one transaction it:
//
//  1. finds the invoice (refundInvoiceTx). With none, the charge was not
//     Hardcount's, and it returns errs.ErrNotFound;
//  2. locks the invoice row, then takes its credit-note lock, and reads the
//     refund's row and everything below after them (the rule at the top of
//     this file);
//  3. writes, in one of the three ways below.
//
// After the commit, a note it issued gets its tax reversal at Stripe, which a
// job retries if it fails. Stripe is not asked for a card refund, because the
// note already holds one (callStripeAfterIssue).
//
// The three ways:
//
//   - alreadyRecorded: a credit note holds the refund, or its row exists and
//     this event does not decide it;
//   - firstSeenInFlight: the refund is new and still in flight;
//   - decideAndRecord: the refund is new and settled, or a newer event settles
//     the row that awaits it.
//
// An unused credit refund takes the two locks the other way round, but the two
// cannot deadlock: it locks the row FOR KEY SHARE, which does not wait for FOR
// NO KEY UPDATE.
//
// The invoice itself never changes, and the customer gets no email. On a
// top-up, the note takes back the unused credit that the refund paid for.
func (s *Service) RecordStripeRefund(ctx context.Context, tenantID string, snap domain.StripeRefundSnapshot) (domain.StripeRefundRecordResult, error) {
	if snap.StripeRefundID == "" || snap.StripePaymentIntentID == "" {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund snapshot needs a refund id and a payment intent id")
	}
	if !snap.Status.Valid() {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund %s: unknown status %q", snap.StripeRefundID, snap.Status)
	}
	if snap.AmountCents <= 0 || strings.TrimSpace(snap.Currency) == "" {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund %s has no amount or no currency", snap.StripeRefundID)
	}
	// A note on a top-up needs the usage not invoiced yet, which is read
	// before the transaction. Only a refund that succeeded can become a note.
	var unbilled int64
	var unbilledErr error
	if snap.Status == domain.StripeRefundSucceeded {
		unbilled, unbilledErr = s.unbilledForRefund(ctx, tenantID, snap)
	}

	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	defer postgres.Rollback(tx)

	invoiceID, err := s.refundInvoiceTx(ctx, tx, snap)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	// Use one time for the note, its line, its issue and the reversal's
	// record.
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)

	inv, err := s.invoices.LockInvoiceRowTx(ctx, tx, tenantID, invoiceID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("lock invoice %s: %w", invoiceID, err)
	}
	if err := s.store.LockCreditNotesTx(ctx, tx, tenantID, invoiceID); err != nil {
		return domain.StripeRefundRecordResult{}, err
	}

	// Read again under the locks: another delivery, or the operator's create,
	// may have recorded this refund since the lookup above.
	held, noteHolds, err := s.store.CreditNoteByStripeRefundTx(ctx, tx, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	row, rowFound, err := s.store.StripeRefundTx(ctx, tx, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	// The cases, in order: this event settles the awaiting row; a note or a
	// row already knows the refund; the refund is new and in flight; it is new
	// and settled.
	settlesAwaiting := !noteHolds && rowFound && row.Outcome == domain.StripeRefundAwaiting &&
		!snap.Status.InFlight() && row.SupersededBy(snap)
	known := noteHolds || rowFound
	inFlight := snap.Status.InFlight()

	var res domain.StripeRefundRecordResult
	var issued domain.CreditNote
	switch {
	case settlesAwaiting:
		// Whether the refund was seen late counts from the first event.
		res, issued, err = s.decideAndRecord(ctx, tx, tenantID, inv, snap, stripeRefundRow(invoiceID, snap, row.FirstEventAt), &row, unbilled, unbilledErr)
	case known:
		res, err = s.alreadyRecorded(ctx, tx, snap, row, rowFound, held, noteHolds)
	case inFlight:
		res, err = s.firstSeenInFlight(ctx, tx, tenantID, stripeRefundRow(invoiceID, snap, snap.EventAt))
	default: // new and settled
		res, issued, err = s.decideAndRecord(ctx, tx, tenantID, inv, snap, stripeRefundRow(invoiceID, snap, snap.EventAt), nil, unbilled, unbilledErr)
	}
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	if issued.ID != "" {
		if _, err := s.callStripeAfterIssue(ctx, tenantID, issued, inv); err != nil {
			slog.WarnContext(ctx, "refund made in Stripe recorded as a credit note; reading it back after its tax reversal failed",
				"credit_note_id", issued.ID, "stripe_refund_id", snap.StripeRefundID, "error", err)
		}
	}
	return res, nil
}

// stripeRefundRow is the row that an event writes for a refund first seen at
// firstSeen. When the event gives no creation time for the refund, the event's
// own time is used.
func stripeRefundRow(invoiceID string, snap domain.StripeRefundSnapshot, firstSeen time.Time) domain.InvoiceStripeRefund {
	rec := domain.InvoiceStripeRefund{
		InvoiceID:             invoiceID,
		StripeRefundID:        snap.StripeRefundID,
		StripePaymentIntentID: snap.StripePaymentIntentID,
		StripeChargeID:        snap.StripeChargeID,
		AmountCents:           snap.AmountCents,
		Currency:              snap.Currency,
		Status:                snap.Status,
		Reason:                snap.Reason,
		FailureReason:         snap.FailureReason,
		RefundCreatedAt:       snap.CreatedAt,
		FirstEventAt:          firstSeen,
		LastEventAt:           snap.EventAt,
		LastStripeEventID:     snap.StripeEventID,
	}
	if rec.RefundCreatedAt.IsZero() {
		rec.RefundCreatedAt = snap.EventAt
	}
	return rec
}

// alreadyRecorded applies an event to a refund that a credit note holds, or
// whose row the event does not decide. When there is a row (rowFound), it takes
// the event if that is newer. When a note holds the refund (noteHolds), the
// note's refund status moves as domain.RefundMove allows.
func (s *Service) alreadyRecorded(ctx context.Context, tx *sql.Tx, snap domain.StripeRefundSnapshot, row domain.InvoiceStripeRefund, rowFound bool, held domain.CreditNote, noteHolds bool) (domain.StripeRefundRecordResult, error) {
	var err error
	res := domain.StripeRefundRecordResult{}
	if rowFound {
		if row.SupersededBy(snap) {
			if row, err = s.store.UpdateStripeRefundSnapshotTx(ctx, tx, row.ID, snap); err != nil {
				return domain.StripeRefundRecordResult{}, err
			}
		}
		res.Refund = &row
	}
	if noteHolds {
		res.CreditNoteID = held.ID
		if _, err := s.applyNoteRefundStatusTx(ctx, tx, snap.StripeRefundID, snap.Status.CreditNoteRefundStatus(), snap.FailureReason); err != nil {
			return domain.StripeRefundRecordResult{}, err
		}
	}
	return res, nil
}

// firstSeenInFlight records a new refund that is still in flight. Nothing is
// decided or sent until a later event settles it.
func (s *Service) firstSeenInFlight(ctx context.Context, tx *sql.Tx, tenantID string, rec domain.InvoiceStripeRefund) (domain.StripeRefundRecordResult, error) {
	rec.Outcome = domain.StripeRefundAwaiting
	rec, err := s.store.InsertStripeRefundTx(ctx, tx, tenantID, rec)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	return domain.StripeRefundRecordResult{Refund: &rec}, nil
}

// decideAndRecord decides a settled refund (decideStripeRefund) and writes the
// outcome: the refund's row, the event payment.refunded_in_stripe and the
// audit row. When the outcome is credit_note, it first issues the note
// (recordRefundCreditNoteTx) and returns it; otherwise the returned note is
// empty. awaiting is the row this event settles, or nil when this is the
// refund's first event.
func (s *Service) decideAndRecord(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, snap domain.StripeRefundSnapshot, rec domain.InvoiceStripeRefund, awaiting *domain.InvoiceStripeRefund, unbilled int64, unbilledErr error) (domain.StripeRefundRecordResult, domain.CreditNote, error) {
	locked, err := s.store.LockNotesTx(ctx, tx, tenantID, inv.ID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	stripeCents, err := s.store.StripeRefundsWithNoNoteTx(ctx, tx, inv.ID, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	leftToReturn, err := amountLeftToReturn(inv, locked.notes, stripeCents)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	d := decideStripeRefund(inv, snap, rec.FirstEventAt, locked.notes, leftToReturn, unbilledErr != nil)
	if d.retry {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, fmt.Errorf("refund %s on invoice %s (%s, payment %s): %w",
			snap.StripeRefundID, inv.ID, inv.Status, inv.PaymentStatus, errRefundInvoiceNotPaidYet)
	}
	if d.reviewReason == domain.StripeRefundReviewCreditNoteNotWritten {
		// Record the refund without its note. The operator can make the note
		// later.
		slog.ErrorContext(ctx, "refund made in Stripe on a top-up recorded without its credit note: the usage not invoiced yet could not be read, so the credit the refund paid for could not be worked out; record it with a credit note linked to the refund",
			"invoice_id", inv.ID, "stripe_refund_id", snap.StripeRefundID, "error", unbilledErr)
	}
	rec.Outcome, rec.ReviewReason = d.outcome, d.reviewReason

	var cn domain.CreditNote
	if d.outcome == domain.StripeRefundRecordedAsCreditNote {
		if cn, err = s.recordRefundCreditNoteTx(ctx, tx, tenantID, inv, locked, leftToReturn, refundToRecord{
			id:            snap.StripeRefundID,
			amountCents:   snap.AmountCents,
			status:        snap.Status,
			reason:        stripeRefundCreditNoteReason(snap.Reason),
			unbilledCents: unbilled,
			origin:        originRecorded,
		}); err != nil {
			return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
		}
		rec.CreditNoteID = cn.ID
	}
	if awaiting == nil {
		rec, err = s.store.InsertStripeRefundTx(ctx, tx, tenantID, rec)
	} else {
		rec, err = s.store.DecideStripeRefundTx(ctx, tx, awaiting.ID, snap, rec.Outcome, rec.ReviewReason, rec.CreditNoteID)
	}
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	// The event carries the invoice as it is, because a refund does not change
	// it (ADR-131). It is sent once per refund, when the outcome is decided.
	if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentRefundedInStripe,
		domain.InvoiceWebhookData(inv, map[string]any{"refund": rec})); err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, fmt.Errorf("enqueue %s: %w", domain.EventPaymentRefundedInStripe, err)
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionUpdate,
		ResourceType:  "invoice",
		ResourceID:    inv.ID,
		ResourceLabel: inv.InvoiceNumber,
		Metadata: withoutEmpty(map[string]any{
			"action":                   "refunded_in_stripe",
			"stripe_refund_id":         rec.StripeRefundID,
			"stripe_payment_intent_id": rec.StripePaymentIntentID,
			"amount_cents":             rec.AmountCents,
			"currency":                 rec.Currency,
			"stripe_status":            string(rec.Status),
			"outcome":                  string(rec.Outcome),
			"review_reason":            string(rec.ReviewReason),
			"credit_note_id":           rec.CreditNoteID,
			"customer_id":              inv.CustomerID,
		}),
	}); err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, fmt.Errorf("audit emission: %w", err)
	}
	return domain.StripeRefundRecordResult{Refund: &rec, CreditNoteID: cn.ID}, cn, nil
}

// stripeRefundDecision is what decideStripeRefund decided. retry means that
// Stripe must deliver the event again.
type stripeRefundDecision struct {
	outcome      domain.StripeRefundOutcome
	reviewReason domain.StripeRefundReviewReason
	retry        bool
}

// decideStripeRefund decides what to do with a refund made in Stripe, once
// Stripe says how it ended (ADR-134). The invoice and its notes (existing) are
// read under their locks. leftToReturn is what the invoice has left to return
// without this refund (amountLeftToReturn). firstSeen is the time of the first
// event Hardcount saw for the refund. usageUnread says that the customer's
// usage not invoiced yet could not be read.
//
// The first row that holds decides:
//
//	#   When                                      Outcome
//	1   the refund failed or was canceled         not_refunded: no money moved
//	2   it has not succeeded yet                  awaiting. The caller sends only settled
//	                                              refunds here; without this row, another
//	                                              one could reach row 10 and get a note
//	3   the invoice is voided, or another         other_payment
//	    payment paid it, or the refund is of
//	    the payment flagged on it as an
//	    anomaly (ADR-068)
//	4   the invoice is not paid                   while the refund is young, Stripe delivers
//	                                              the event again, as the payment may be
//	                                              recorded in a moment; later, flagged
//	                                              invoice_not_paid
//	5   its currency is not the invoice's         flagged currency_mismatch
//	6   Hardcount saw it late                     flagged seen_late
//	    (domain.StripeRefundSeenLate)
//	7   a note on the invoice has a card refund   flagged credit_note_refund_failed: this
//	    that failed                               refund may replace that one, and only the
//	                                              operator knows
//	8   it is more than leftToReturn              flagged exceeds_creditable
//	9   it is on a top-up, and usageUnread        flagged credit_note_not_written: the credit
//	                                              to take back cannot be worked out
//	10  otherwise                                 credit_note
//
// When more than one of rows 4 to 9 holds, their order picks the reason the
// operator reads.
func decideStripeRefund(inv domain.Invoice, snap domain.StripeRefundSnapshot, firstSeen time.Time, existing []domain.CreditNote, leftToReturn int64, usageUnread bool) stripeRefundDecision {
	review := func(r domain.StripeRefundReviewReason) stripeRefundDecision {
		return stripeRefundDecision{outcome: domain.StripeRefundNeedsReview, reviewReason: r}
	}
	paid := inv.PaidAndSucceeded()
	// A voided invoice was never paid, so even the payment it still names (a
	// charge that succeeded after the void) is another payment.
	own := snap.StripePaymentIntentID == inv.StripePaymentIntentID
	otherPayment := inv.Status == domain.InvoiceVoided || !own && (paid || snap.StripePaymentIntentID == inv.PaymentAnomalyPaymentIntentID)
	failed := failedCardRefunds(existing)
	switch {
	case snap.Status.MovedNoMoney():
		return stripeRefundDecision{outcome: domain.StripeRefundNotRefunded}
	case snap.Status != domain.StripeRefundSucceeded:
		return stripeRefundDecision{outcome: domain.StripeRefundAwaiting}
	case otherPayment:
		return stripeRefundDecision{outcome: domain.StripeRefundOtherPayment}
	case !paid && snap.Young:
		return stripeRefundDecision{retry: true}
	case !paid:
		return review(domain.StripeRefundReviewInvoiceNotPaid)
	case !strings.EqualFold(snap.Currency, inv.Currency):
		return review(domain.StripeRefundReviewCurrencyMismatch)
	case domain.StripeRefundSeenLate(snap.CreatedAt, firstSeen):
		return review(domain.StripeRefundReviewSeenLate)
	case len(failed) > 0:
		return review(domain.StripeRefundReviewCreditNoteRefundFailed)
	case snap.AmountCents > leftToReturn:
		return review(domain.StripeRefundReviewExceedsCreditable)
	case inv.BillingReason == domain.BillingReasonTopup && usageUnread:
		return review(domain.StripeRefundReviewCreditNoteNotWritten)
	}
	return stripeRefundDecision{outcome: domain.StripeRefundRecordedAsCreditNote}
}

// stripeRefundCreditNoteReason is the reason on a note that records a refund:
// "Refunded in Stripe", and the reason chosen in Stripe if there is one.
func stripeRefundCreditNoteReason(stripeReason string) string {
	r := strings.TrimSpace(strings.ReplaceAll(stripeReason, "_", " "))
	if r == "" {
		return "Refunded in Stripe"
	}
	return "Refunded in Stripe: " + r
}

// refundToRecord is a refund made in Stripe, as the note that records it needs
// it.
type refundToRecord struct {
	id          string
	amountCents int64
	status      domain.StripeRefundStatus
	reason      string // the note's reason
	// unbilledCents is the usage not invoiced yet, read before the
	// transaction. A note on a top-up counts it as credit already used.
	unbilledCents int64
	origin        string // who recorded it, for the audit rows
}

// Who recorded the refund, in the note's audit rows: Hardcount, from Stripe's
// event, or an operator.
const (
	originRecorded = "stripe_refund"
	originLinked   = "stripe_refund_linked"
)

// recordRefundCreditNoteTx issues the credit note that records a refund made
// in Stripe, with its audit rows. Every such note is made here. The note is
// inserted and issued on one transaction, so nobody sees a draft.
//
// The caller holds the invoice row and the credit-note lock. Under them it
// read the notes (locked), worked out leftToReturn (amountLeftToReturn) and
// checked that the refund fits.
func (s *Service) recordRefundCreditNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, locked LockedNotes, leftToReturn int64, refund refundToRecord) (domain.CreditNote, error) {
	cn, err := s.issueRefundNoteTx(ctx, tx, tenantID, inv, locked, leftToReturn, refund)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("record refund %s as a credit note: %w", refund.id, err)
	}
	if err := s.auditNoteTx(ctx, tx, domain.AuditActionCreate, cn, createdMetadata(cn, map[string]any{
		"origin":           refund.origin,
		"stripe_refund_id": refund.id,
	})); err != nil {
		return domain.CreditNote{}, fmt.Errorf("audit emission: %w", err)
	}
	if err := s.auditIssuedTx(ctx, tx, cn, map[string]any{
		"refund_amount_cents": cn.RefundAmountCents,
		"origin":              refund.origin,
		"stripe_refund_id":    refund.id,
		"refund_status":       string(cn.RefundStatus),
	}); err != nil {
		return domain.CreditNote{}, err
	}
	return cn, nil
}

// issueRefundNoteTx makes recordRefundCreditNoteTx's note. The note has one
// line, for the whole refund with its tax, and its card refund is this refund,
// already made. On a top-up it also takes back the unused credit the refund
// paid for.
func (s *Service) issueRefundNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, locked LockedNotes, leftToReturn int64, refund refundToRecord) (domain.CreditNote, error) {
	amount := refund.amountCents
	split, err := s.noteTaxTx(ctx, tx, inv, amount, locked.notes)
	if err != nil {
		return domain.CreditNote{}, err
	}
	note := domain.CreditNote{
		InvoiceID:          inv.ID,
		CustomerID:         inv.CustomerID,
		Status:             domain.CreditNoteDraft,
		Reason:             refund.reason,
		SubtotalCents:      split.net,
		TaxAmountCents:     split.tax,
		TaxLines:           split.lines,
		TotalCents:         amount,
		RefundAmountCents:  amount,
		Currency:           inv.Currency,
		RefundStatus:       refund.status.CreditNoteRefundStatus(),
		StripeRefundID:     refund.id,
		RecordedFromStripe: true,
	}
	if inv.BillingReason == domain.BillingReasonTopup {
		topup, err := s.lockPaidTopupTx(ctx, tx, tenantID, inv, refund.unbilledCents)
		if err != nil {
			return domain.CreditNote{}, err
		}
		note.RevokedCreditCents = topup.creditToRevokeFor(amount, leftToReturn)
	}
	line := domain.CreditNoteLineItem{
		Description:     "Refund made in Stripe (" + refund.id + ")",
		Quantity:        1,
		UnitAmountCents: amount,
		AmountCents:     amount,
	}
	return s.issueNoteTx(ctx, tx, tenantID, inv, locked, note, []domain.CreditNoteLineItem{line})
}

// unbilledForRefund reads the usage not invoiced yet of the customer whose
// top-up is refunded, before RecordStripeRefund's transaction. It returns 0
// for a refund on any other invoice. When the usage cannot be read it returns
// an error, never 0: the refund is then recorded without its note
// (credit_note_not_written).
func (s *Service) unbilledForRefund(ctx context.Context, tenantID string, snap domain.StripeRefundSnapshot) (int64, error) {
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	invoiceID, err := s.refundInvoiceTx(ctx, tx, snap)
	postgres.Rollback(tx)
	if err != nil {
		return 0, fmt.Errorf("find the refund's invoice: %w", err)
	}
	inv, err := s.invoices.Get(ctx, tenantID, invoiceID)
	if err != nil {
		return 0, fmt.Errorf("read the refund's invoice: %w", err)
	}
	if inv.BillingReason != domain.BillingReasonTopup {
		return 0, nil
	}
	return s.UnbilledUsageCents(ctx, tenantID, inv)
}

// refundInvoiceTx finds the invoice of a refund made in Stripe: from the
// refund's row, else from the credit note that holds it, else by its
// PaymentIntent. It returns errs.ErrNotFound when no invoice has it.
func (s *Service) refundInvoiceTx(ctx context.Context, tx *sql.Tx, snap domain.StripeRefundSnapshot) (string, error) {
	invoiceID, err := s.store.InvoiceForStripeRefundTx(ctx, tx, snap.StripeRefundID)
	if errors.Is(err, errs.ErrNotFound) {
		invoiceID, err = s.piInvoices.InvoiceForPaymentIntentTx(ctx, tx, snap.StripePaymentIntentID)
	}
	return invoiceID, err
}

// errUsageUnread refuses an operator's action on a top-up when the usage not
// invoiced yet could not be read. Nothing was written, so the request can be
// sent again.
func errUsageUnread(err error) error {
	return errs.Unavailable("unbilled_usage_unavailable",
		"Hardcount could not read the customer's usage not invoiced yet, so it wrote nothing; try again in a moment.", err)
}

// applyNoteRefundStatusTx moves the refund status of the note that holds
// stripeRefundID, as an event may (domain.RefundMove). It writes an audit row
// only when the status moved, so a repeated or late event writes none. found
// is false when no note holds the ID.
func (s *Service) applyNoteRefundStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus, failureReason string) (found bool, err error) {
	cn, flipped, found, err := s.store.ApplyRefundWebhookStatusTx(ctx, tx, stripeRefundID, status)
	if err != nil {
		return false, fmt.Errorf("apply refund status: %w", err)
	}
	if flipped {
		if err := s.auditNoteTx(ctx, tx, domain.AuditActionUpdate, cn, withoutEmpty(map[string]any{
			"action":                  "refund_status_changed",
			"refund_status":           string(status),
			"stripe_refund_id":        stripeRefundID,
			"invoice_id":              cn.InvoiceID,
			"customer_id":             cn.CustomerID,
			"provider_failure_reason": failureReason,
		})); err != nil {
			return false, fmt.Errorf("audit emission: %w", err)
		}
	}
	return found, nil
}

// maxDismissNoteLen is the most characters in an operator's note on a
// dismissed refund.
const maxDismissNoteLen = 1000

// DismissStripeRefund records that the operator dealt with a flagged refund
// outside Hardcount, with their note, and clears its notice. Only a refund
// flagged needs_review can be dismissed. It takes no invoice lock; the top of
// this file says why.
func (s *Service) DismissStripeRefund(ctx context.Context, tenantID, invoiceID, stripeRefundID, note string) (domain.InvoiceStripeRefund, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return domain.InvoiceStripeRefund{}, errs.Required("note")
	}
	if utf8.RuneCountInString(note) > maxDismissNoteLen {
		return domain.InvoiceStripeRefund{}, errs.Invalid("note", fmt.Sprintf("must be at most %d characters", maxDismissNoteLen))
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	defer postgres.Rollback(tx)

	row, found, err := s.store.StripeRefundTx(ctx, tx, stripeRefundID)
	if err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	if !found || row.InvoiceID != invoiceID {
		return domain.InvoiceStripeRefund{}, errs.ErrNotFound
	}
	if row, err = s.store.DismissStripeRefundTx(ctx, tx, row.ID, note, clock.Now(ctx)); err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:       domain.AuditActionUpdate,
		ResourceType: "invoice",
		ResourceID:   invoiceID,
		Metadata: map[string]any{
			"action":           "stripe_refund_dismissed",
			"stripe_refund_id": row.StripeRefundID,
			"amount_cents":     row.AmountCents,
			"currency":         row.Currency,
			"review_reason":    string(row.ReviewReason),
			"note":             note,
		},
	}); err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("audit emission: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	return row, nil
}

// ListStripeRefunds returns the refunds of the invoice's payments made in
// Stripe outside Hardcount, oldest first.
func (s *Service) ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	return s.store.ListStripeRefundsByInvoice(ctx, tenantID, invoiceID)
}

// StripeRefundsNeedingReview returns, by invoice ID, how many refunds made in
// Stripe are flagged, and the one a refunded_in_stripe notice would show. That
// is the newest one flagged credit_note_not_written, because credit still
// waits to be taken back, else the newest flagged. An invoice's other notices
// can win over it.
func (s *Service) StripeRefundsNeedingReview(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error) {
	return s.store.StripeRefundsNeedingReviewByInvoices(ctx, tenantID, invoiceIDs)
}

// linkedStripeRefund is a refund the operator asked to record (POST
// /v1/credit-notes), as read from Stripe. inv is the invoice as it was before
// the transaction locks it.
type linkedStripeRefund struct {
	inv   domain.Invoice
	facts domain.StripeRefundFacts
}

// checkLinkedStripeRefund reads the refund the operator named from Stripe and
// checks that a note can record it (checkStripeRefundFacts). The checks
// against Hardcount's own records run later, under the credit-note lock, in
// createAndIssueLinked.
func (s *Service) checkLinkedStripeRefund(ctx context.Context, tenantID string, input CreateInput) (*linkedStripeRefund, error) {
	inv, err := s.invoices.Get(ctx, tenantID, input.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("invoice not found: %w", err)
	}
	if !inv.PaidAndSucceeded() {
		return nil, errs.Invalid("stripe_refund_id", "a refund made in Stripe can be linked only on a paid invoice")
	}
	facts, err := s.refundReader.ReadRefund(ctx, input.StripeRefundID)
	if err != nil {
		return nil, err
	}
	if err := checkStripeRefundFacts(facts, inv); err != nil {
		return nil, err
	}
	return &linkedStripeRefund{inv: inv, facts: facts}, nil
}

// checkStripeRefundFacts refuses a refund the operator cannot record or
// attach. It must be of the invoice's own payment and currency, not made by
// Hardcount, and have succeeded. A pending one is recorded by Hardcount itself
// when it succeeds.
func checkStripeRefundFacts(facts domain.StripeRefundFacts, inv domain.Invoice) error {
	switch {
	case facts.HardcountCreditNoteID != "":
		return errs.Invalid("stripe_refund_id", "Hardcount made this refund for credit note "+facts.HardcountCreditNoteID+"; it is not a refund made in Stripe")
	case facts.PaymentIntentID == "" || facts.PaymentIntentID != inv.StripePaymentIntentID:
		return errs.Invalid("stripe_refund_id", "this refund is not of the payment that paid this invoice")
	case facts.Status.MovedNoMoney():
		return errs.Invalid("stripe_refund_id", "this refund "+string(facts.Status)+" at Stripe, so no money went back to the customer")
	case facts.Status != domain.StripeRefundSucceeded:
		return errs.Invalid("stripe_refund_id", "this refund is still "+string(facts.Status)+" at Stripe; Hardcount records it once it succeeds")
	case !strings.EqualFold(facts.Currency, inv.Currency):
		return errs.Invalid("stripe_refund_id", fmt.Sprintf("this refund is in %s and the invoice in %s", strings.ToUpper(facts.Currency), inv.Currency))
	}
	return nil
}

// linkUnderLockTx checks that no note on the invoice holds the refund, and
// that its row, if it has one, may still be recorded. It returns that row, or
// nil. The caller holds the invoice row and the credit-note lock.
func (s *Service) linkUnderLockTx(ctx context.Context, tx *sql.Tx, invoiceID, stripeRefundID string, existingCNs []domain.CreditNote) (*domain.InvoiceStripeRefund, error) {
	for _, cn := range existingCNs {
		if cn.StripeRefundID == stripeRefundID {
			return nil, errs.InvalidState("credit note " + cn.CreditNoteNumber + " already records this refund")
		}
	}
	row, found, err := s.store.StripeRefundTx(ctx, tx, stripeRefundID)
	if err != nil || !found {
		return nil, err
	}
	if err := linkableRow(row, invoiceID); err != nil {
		return nil, err
	}
	return &row, nil
}

// linkableRow refuses a refund's row that a note on invoiceID cannot record.
// The row must be of this invoice, and flagged needs_review or dismissed.
func linkableRow(row domain.InvoiceStripeRefund, invoiceID string) error {
	if row.InvoiceID != invoiceID {
		return errs.Invalid("stripe_refund_id", "this refund was recorded against another invoice")
	}
	switch row.Outcome {
	case domain.StripeRefundNeedsReview, domain.StripeRefundDismissed:
		return nil
	case domain.StripeRefundAwaiting:
		return errs.InvalidState("this refund is still in flight at Stripe; Hardcount records it once it succeeds")
	case domain.StripeRefundOtherPayment:
		return errs.Invalid("stripe_refund_id", "this refund is of a payment that did not pay this invoice")
	case domain.StripeRefundNotRefunded:
		return errs.Invalid("stripe_refund_id", "this refund moved no money")
	default:
		return errs.InvalidState("this refund is already recorded as a credit note")
	}
}

// linkedRefundFits refuses a refund larger than leftToReturn, what the invoice
// has left to return (amountLeftToReturn). The refusal says how much of the
// invoice the notes took, and how much the refunds that no note holds took
// (stripeCents). When a note's card refund failed, it also says what to do
// instead.
func linkedRefundFits(inv domain.Invoice, amount, leftToReturn int64, notes []domain.CreditNote, stripeCents int64) error {
	if amount <= leftToReturn {
		return nil
	}
	money := func(cents int64) string { return moneyText(cents, inv.Currency) }
	credited := inv.TotalAmountCents - leftToReturn - stripeCents
	return withFailedCardRefundWay(errs.Invalid("stripe_refund_id", fmt.Sprintf(
		"this refund (%s) is more than the invoice has left to credit (%s): %s invoiced, %s already credited by credit notes, %s by refunds made in Stripe that no credit note holds",
		money(amount), money(max(leftToReturn, 0)), money(inv.TotalAmountCents), money(credited), money(stripeCents))), notes)
}

// createAndIssueLinked records, in one transaction, the refund made in Stripe
// that the operator named: it issues the note (recordRefundCreditNoteTx) and
// marks the refund's flagged row, if any, as recorded by it. Both must commit
// together: a failed issue would leave the row saying recorded, and a draft
// that holds a refund could not be voided.
//
// It locks as RecordStripeRefund does. After the commit only the tax reversal
// is sent to Stripe (callStripeAfterIssue).
func (s *Service) createAndIssueLinked(ctx context.Context, tenantID string, input CreateInput, link *linkedStripeRefund) (domain.CreditNote, error) {
	// On a top-up the note takes back the credit the refund paid for. That
	// needs the usage not invoiced yet, read before the transaction.
	var unbilled int64
	if link.inv.BillingReason == domain.BillingReasonTopup {
		var err error
		if unbilled, err = s.UnbilledUsageCents(ctx, tenantID, link.inv); err != nil {
			return domain.CreditNote{}, errUsageUnread(err)
		}
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = stripeRefundCreditNoteReason(link.facts.Reason)
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("begin linked credit note tx: %w", err)
	}
	defer postgres.Rollback(tx)
	inv, err := s.invoices.LockInvoiceRowTx(ctx, tx, tenantID, input.InvoiceID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("lock invoice: %w", err)
	}
	if !inv.PaidAndSucceeded() {
		return domain.CreditNote{}, errs.Invalid("stripe_refund_id", "a refund made in Stripe can be linked only on a paid invoice")
	}
	locked, err := s.store.LockNotesTx(ctx, tx, tenantID, inv.ID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// Check this before the amounts. A note that already records the refund
	// uses up what is left, and the refusal would name the wrong reason.
	row, err := s.linkUnderLockTx(ctx, tx, inv.ID, link.facts.ID, locked.notes)
	if err != nil {
		return domain.CreditNote{}, err
	}
	stripeCents, err := s.store.StripeRefundsWithNoNoteTx(ctx, tx, inv.ID, link.facts.ID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	leftToReturn, err := amountLeftToReturn(inv, locked.notes, stripeCents)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if err := linkedRefundFits(inv, link.facts.AmountCents, leftToReturn, locked.notes, stripeCents); err != nil {
		return domain.CreditNote{}, err
	}
	cn, err := s.recordRefundCreditNoteTx(ctx, tx, tenantID, inv, locked, leftToReturn, refundToRecord{
		id:            link.facts.ID,
		amountCents:   link.facts.AmountCents,
		status:        link.facts.Status,
		reason:        reason,
		unbilledCents: unbilled,
		origin:        originLinked,
	})
	if err != nil {
		return domain.CreditNote{}, err
	}
	if row != nil {
		if _, err := s.store.LinkStripeRefundTx(ctx, tx, row.ID, cn.ID); err != nil {
			return domain.CreditNote{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, fmt.Errorf("commit linked credit note: %w", err)
	}
	return s.callStripeAfterIssue(ctx, tenantID, cn, inv)
}

// blockedAction is the two sentences of refundBlockedByStripeRefund's refusal
// for one action: when the other refund is not recorded, and when it is still
// in flight.
type blockedAction struct{ unrecorded, inFlight string }

var (
	blockRetry = blockedAction{
		unrecorded: "If it replaces this refund, attach it to this credit note; otherwise record it or dismiss it. Then retry. Retrying now could refund the customer twice.",
		inFlight:   "Wait for Stripe to settle it, then retry. Retrying now could refund the customer twice.",
	}
	blockMark = blockedAction{
		unrecorded: "If it replaces this refund, attach it to this credit note; otherwise record it or dismiss it. Then mark this refund as returned another way if it still is: that refund may be its money.",
		inFlight:   "Wait for Stripe to settle it before you mark this refund as returned another way: it may be its money.",
	}
	blockUnusedCreditRefund = blockedAction{
		unrecorded: "Record it or dismiss it first, then refund the unused credit: that refund may already be this money.",
		inFlight:   "Wait for Stripe to settle it, then refund the unused credit: that refund may already be this money.",
	}
)

// refundBlockedByStripeRefund stops a customer from being refunded twice
// (ADR-134). While the invoice has a refund made in Stripe that is flagged or
// still in flight, the operator may have refunded by hand what this action
// would send. So Retry refund, "returned another way" and an unused credit
// refund are refused until that refund is recorded, attached to a note or
// dismissed.
//
// Pass tx when the caller holds the credit-note lock, so the read takes no
// second connection. With nil it reads on a transaction of its own.
func (s *Service) refundBlockedByStripeRefund(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, action blockedAction) error {
	var rows []domain.InvoiceStripeRefund
	var err error
	if tx != nil {
		rows, err = s.store.ListStripeRefundsByInvoiceTx(ctx, tx, invoiceID)
	} else {
		rows, err = s.store.ListStripeRefundsByInvoice(ctx, tenantID, invoiceID)
	}
	if err != nil {
		return fmt.Errorf("read refunds made in Stripe on the invoice: %w", err)
	}
	for _, r := range rows {
		switch r.Outcome {
		case domain.StripeRefundNeedsReview:
			return errs.InvalidState(fmt.Sprintf(
				"A refund of %s was made in Stripe on this invoice (%s) and is not recorded here. %s",
				moneyText(r.AmountCents, r.Currency), r.StripeRefundID, action.unrecorded)).WithCode("stripe_refund_unresolved")
		case domain.StripeRefundAwaiting:
			return errs.InvalidState(fmt.Sprintf(
				"A refund of %s made in Stripe on this invoice (%s) is still in flight. %s",
				moneyText(r.AmountCents, r.Currency), r.StripeRefundID, action.inFlight)).WithCode("stripe_refund_unresolved")
		}
	}
	return nil
}

// AttachStripeRefund makes a refund made in Stripe the card refund of an
// issued credit note whose own refund failed: the operator refunded by hand
// what the note was for.
//
// Stripe must say that the refund is of the invoice's payment, was not made by
// Hardcount, succeeded, and is exactly the note's refund amount. Then, under
// the invoice row and credit-note locks, no note may hold it, and its row, if
// any, must be flagged or dismissed. The note takes the refund only if it
// still holds the failed one. The note, the refund's row and the audit row
// change in one transaction.
//
// There is no new note, no call to Stripe and no second tax reversal, because
// the note reversed its tax when it was issued. Hardcount never matches a
// refund to a note by its amount on its own.
func (s *Service) AttachStripeRefund(ctx context.Context, tenantID, creditNoteID, stripeRefundID string) (domain.CreditNote, error) {
	stripeRefundID = strings.TrimSpace(stripeRefundID)
	if stripeRefundID == "" {
		return domain.CreditNote{}, errs.Required("stripe_refund_id")
	}
	cn, err := s.store.Get(ctx, tenantID, creditNoteID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// Refuse here with words for the operator. The store checks the same move
	// again when it writes (domain.RefundMove).
	if cn.Status != domain.CreditNoteIssued || cn.RefundStatus != domain.RefundFailed || cn.RefundAmountCents <= 0 {
		return domain.CreditNote{}, errs.InvalidState("a refund made in Stripe can be attached only to an issued credit note whose card refund failed")
	}
	inv, err := s.invoices.Get(ctx, tenantID, cn.InvoiceID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("get invoice: %w", err)
	}
	facts, err := s.refundReader.ReadRefund(ctx, stripeRefundID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if err := checkStripeRefundFacts(facts, inv); err != nil {
		return domain.CreditNote{}, err
	}
	if facts.AmountCents != cn.RefundAmountCents {
		return domain.CreditNote{}, errs.Invalid("stripe_refund_id", fmt.Sprintf(
			"this refund is %s and the credit note's card refund is %s; attach only a refund of the same amount",
			moneyText(facts.AmountCents, inv.Currency), moneyText(cn.RefundAmountCents, inv.Currency)))
	}

	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	defer postgres.Rollback(tx)
	if _, err := s.invoices.LockInvoiceRowTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
		return domain.CreditNote{}, fmt.Errorf("lock invoice: %w", err)
	}
	if err := s.store.LockCreditNotesTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
		return domain.CreditNote{}, err
	}
	if holder, found, err := s.store.CreditNoteByStripeRefundTx(ctx, tx, stripeRefundID); err != nil {
		return domain.CreditNote{}, err
	} else if found {
		return domain.CreditNote{}, errs.InvalidState("credit note " + holder.CreditNoteNumber + " already records this refund")
	}
	row, rowFound, err := s.store.StripeRefundTx(ctx, tx, stripeRefundID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if rowFound {
		if err := linkableRow(row, cn.InvoiceID); err != nil {
			return domain.CreditNote{}, err
		}
	}
	status := facts.Status.CreditNoteRefundStatus()
	attached, err := s.store.AttachStripeRefundTx(ctx, tx, cn.ID, cn.StripeRefundID, stripeRefundID, status)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if !attached {
		return domain.CreditNote{}, errs.InvalidState("the credit note's refund changed since it was read; reload it and try again")
	}
	if rowFound {
		if _, err := s.store.LinkStripeRefundTx(ctx, tx, row.ID, cn.ID); err != nil {
			return domain.CreditNote{}, err
		}
	}
	if err := s.auditNoteTx(ctx, tx, domain.AuditActionUpdate, cn, withoutEmpty(map[string]any{
		"action":                 "stripe_refund_attached",
		"stripe_refund_id":       stripeRefundID,
		"prior_stripe_refund_id": cn.StripeRefundID,
		"refund_status":          string(status),
		"prior_refund_status":    string(cn.RefundStatus),
		"invoice_id":             cn.InvoiceID,
		"customer_id":            cn.CustomerID,
		"refund_amount_cents":    cn.RefundAmountCents,
	})); err != nil {
		return domain.CreditNote{}, fmt.Errorf("audit emission: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, err
	}
	return s.store.Get(ctx, tenantID, cn.ID)
}
