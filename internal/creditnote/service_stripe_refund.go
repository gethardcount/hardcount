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
// An operator who refunds a Hardcount payment in the Stripe dashboard leaves
// Hardcount's books, the customer's documents and Stripe Tax saying the
// invoice was paid in full. RecordStripeRefund is the one writer that
// records such a refund: as an issued credit note whose card refund is that
// refund, when the refund is plainly a refund of the invoice's own payment,
// and otherwise as a flagged row the operator acts on.
//
// The rule for every write to invoice_stripe_refunds but the operator's
// Dismiss: the write runs after the refund's invoice row is locked FOR NO
// KEY UPDATE, on the same transaction, and every value it compares or sets
// from the refund's row comes from a read made after that lock. Those
// writers are RecordStripeRefund, AttachStripeRefund and the operator's link
// at create (createAndIssueLinked). The lookup
// before the lock only finds the invoice: a refund's row names its invoice,
// and invoice_id is never rewritten. The same writers take the invoice's
// credit-note lock next, as every writer of its credit notes does; the
// double-refund guard reads refund rows under that lock
// (refundBlockedByStripeRefund).
//
// DismissStripeRefund takes no invoice lock. It writes only the operator's
// decision on a flagged refund, as one conditional update from needs_review,
// and no other writer's decision tells needs_review from dismissed. Its
// update changes no key column, so it never waits for an invoice row, and a
// writer that holds one and meets the refund's row waits only until the
// Dismiss commits (playbook item 8).

// PaymentIntentInvoiceFinder finds the invoice a Stripe PaymentIntent paid or
// was charged for, on the caller's tx. invoice.PostgresStore implements it
// (the dispute lookup). errs.ErrNotFound when no invoice holds it.
type PaymentIntentInvoiceFinder interface {
	InvoiceForPaymentIntentTx(ctx context.Context, tx *sql.Tx, paymentIntentID string) (string, error)
}

// OutboxEnqueuer queues an outbound webhook event on the caller's tx
// (ADR-040). webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// RefundReader reads one refund from Stripe, for the operator's link of a
// refund to a credit note at create: the link is made only for a refund
// Stripe says exists, on this invoice's payment, and not made by Hardcount.
type RefundReader interface {
	ReadRefund(ctx context.Context, refundID string) (domain.StripeRefundFacts, error)
}

// SetStripeRefundRecording wires what RecordStripeRefund needs beside the
// credit-note store: the invoice lookup by PaymentIntent, and the outbox that
// carries payment.refunded_in_stripe. Both are required.
func (s *Service) SetStripeRefundRecording(invoices PaymentIntentInvoiceFinder, outbox OutboxEnqueuer) {
	s.piInvoices, s.outbox = invoices, outbox
}

// SetRefundReader wires the Stripe read the link at create makes. Without it
// a create that names stripe_refund_id is refused.
func (s *Service) SetRefundReader(r RefundReader) { s.refundReader = r }

// errRefundInvoiceNotPaidYet asks Stripe to deliver a refund event again: the
// refund is of a payment on an invoice Hardcount has not marked paid yet, and
// is young enough that the payment's own record may still be on its way (a
// hosted-page payment refunded at once).
var errRefundInvoiceNotPaidYet = errors.New("refund of a payment on an invoice not paid yet; the payment may not be recorded yet")

// RecordStripeRefund records one refund webhook's snapshot of a refund that
// does not carry hardcount_cn_id, in one transaction:
//
//  1. the invoice is found (refundInvoiceTx). No invoice holds it:
//     errs.ErrNotFound, the charge was not Hardcount's;
//  2. the invoice row is locked FOR NO KEY UPDATE, then the invoice's
//     credit-note lock (playbook item 8), and the refund's row and every
//     check below are read after them (the rule at the top of this file).
//     An unused credit refund takes the two the other way round, the
//     credit-note lock and then the row FOR KEY SHARE, and cannot deadlock
//     with this: FOR KEY SHARE does not wait for FOR NO KEY UPDATE;
//  3. one of the three paths below writes, chosen by what is read under
//     the locks;
//  4. the transaction commits. A note decideAndRecord issued then gets its
//     Stripe calls after the commit (runPostIssueExternalLegs): the card
//     refund is skipped, since the note holds the refund id, and the tax
//     reversal runs, retried by a job if it fails.
//
// The three paths:
//   - alreadyRecorded: a credit note holds the refund id (a refund Hardcount
//     made before refunds carried hardcount_cn_id, a note this recorded, or
//     one the operator linked or attached), or the refund's row exists and
//     this snapshot does not decide it;
//   - firstSeenInFlight: the refund is new and still in flight;
//   - decideAndRecord: the refund is new and settled, or its awaiting row
//     gets a newer snapshot saying it succeeded, failed or was canceled
//     (settlesAwaiting). Whether Hardcount saw the refund late
//     (domain.StripeRefundSeenLate, over 24 hours) counts from the first
//     event it saw for the refund.
//
// The usage not invoiced yet, which a note on a top-up needs, is read before
// the transaction. The invoice itself is never written. On a top-up, taking
// back the note's credit is the only credit ledger write. Nothing here emails
// the customer.
func (s *Service) RecordStripeRefund(ctx context.Context, tenantID string, snap domain.StripeRefundSnapshot) (domain.StripeRefundRecordResult, error) {
	if s.piInvoices == nil || s.outbox == nil {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("recording refunds made in Stripe is not wired (call SetStripeRefundRecording)")
	}
	if snap.StripeRefundID == "" || snap.StripePaymentIntentID == "" {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund snapshot needs a refund id and a payment intent id")
	}
	if !snap.Status.Valid() {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund %s: unknown status %q", snap.StripeRefundID, snap.Status)
	}
	if snap.AmountCents <= 0 || strings.TrimSpace(snap.Currency) == "" {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("refund %s has no amount or no currency", snap.StripeRefundID)
	}
	// The note on a top-up needs the usage not invoiced yet, read before the
	// transaction; only a succeeded refund can become a note.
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
	// The note, its line, its issue and the tax stamp after the commit read
	// one instant.
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)

	inv, err := s.invoices.LockForCreditNoteTx(ctx, tx, tenantID, invoiceID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, fmt.Errorf("lock invoice %s: %w", invoiceID, err)
	}
	if err := s.store.LockInvoiceTx(ctx, tx, tenantID, invoiceID); err != nil {
		return domain.StripeRefundRecordResult{}, err
	}

	// Re-read under the locks: a concurrent delivery, or the operator's link,
	// may have recorded this refund since the lookup above.
	held, noteHolds, err := s.store.CreditNoteByStripeRefundTx(ctx, tx, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	row, rowFound, err := s.store.StripeRefundTx(ctx, tx, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	// Four cases, tried in this order: a newer snapshot settles the refund's
	// awaiting row; a note or a row already knows the refund; the refund is
	// new and in flight; it is new and settled.
	settlesAwaiting := !noteHolds && rowFound && row.Outcome == domain.StripeRefundAwaiting &&
		!snap.Status.InFlight() && row.SupersededBy(snap)
	known := noteHolds || rowFound
	inFlight := snap.Status.InFlight()

	var res domain.StripeRefundRecordResult
	var issued domain.CreditNote
	switch {
	case settlesAwaiting:
		// The 24-hour rule is measured from the awaiting row's first event.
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
		if _, err := s.runPostIssueExternalLegs(ctx, tenantID, issued, inv); err != nil {
			slog.WarnContext(ctx, "refund made in Stripe recorded as a credit note; reading it back after its tax reversal failed",
				"credit_note_id", issued.ID, "stripe_refund_id", snap.StripeRefundID, "error", err)
		}
	}
	return res, nil
}

// stripeRefundRow is the row a refund's snapshot writes, first seen at
// firstSeen. A snapshot with no creation time takes its event's.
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

// alreadyRecorded applies a snapshot of a refund a credit note holds, or whose
// row this snapshot does not decide: the row takes the snapshot if it is
// newer, and the holding note's refund status moves monotonically, as from
// any refund webhook. When a note and a row both hold the refund, both
// happen.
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

// firstSeenInFlight records a refund first seen still in flight as awaiting
// its outcome. Nothing is recorded or sent until a later event decides it.
func (s *Service) firstSeenInFlight(ctx context.Context, tx *sql.Tx, tenantID string, rec domain.InvoiceStripeRefund) (domain.StripeRefundRecordResult, error) {
	rec.Outcome = domain.StripeRefundAwaiting
	rec, err := s.store.InsertStripeRefundTx(ctx, tx, tenantID, rec)
	if err != nil {
		return domain.StripeRefundRecordResult{}, err
	}
	return domain.StripeRefundRecordResult{Refund: &rec}, nil
}

// decideAndRecord decides a refund (decideStripeRefund) and writes the
// outcome: the row (inserted, or its awaiting row decided),
// payment.refunded_in_stripe and the audit row. For a credit_note outcome it
// first inserts and issues the note, with its refund already done; on a
// top-up the note also takes back the unused credit the refund paid for
// (recordRefundCreditNoteTx). It returns the note, empty for any other
// outcome. awaiting is the awaiting row this snapshot decides, nil when this
// is the first event Hardcount saw for the refund.
func (s *Service) decideAndRecord(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, snap domain.StripeRefundSnapshot, rec domain.InvoiceStripeRefund, awaiting *domain.InvoiceStripeRefund, unbilled int64, unbilledErr error) (domain.StripeRefundRecordResult, domain.CreditNote, error) {
	locked, err := s.store.LockNotesTx(ctx, tx, tenantID, inv.ID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	card, err := s.cardRoomTx(ctx, tx, inv, snap.StripeRefundID)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	d, err := decideStripeRefund(inv, snap, rec.FirstEventAt, locked.notes, card, unbilledErr != nil)
	if err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, err
	}
	if d.retry {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, fmt.Errorf("refund %s on invoice %s (%s, payment %s): %w",
			snap.StripeRefundID, inv.ID, inv.Status, inv.PaymentStatus, errRefundInvoiceNotPaidYet)
	}
	if d.reviewReason == domain.StripeRefundReviewCreditNoteNotWritten {
		// The refund is recorded whatever the credit says; its note waits for
		// the operator's linked create.
		slog.ErrorContext(ctx, "refund made in Stripe on a top-up recorded without its credit note: the usage not invoiced yet could not be read, so the credit the refund paid for could not be worked out; record it with a credit note linked to the refund",
			"invoice_id", inv.ID, "stripe_refund_id", snap.StripeRefundID, "error", unbilledErr)
	}
	rec.Outcome, rec.ReviewReason = d.outcome, d.reviewReason

	var cn domain.CreditNote
	if d.outcome == domain.StripeRefundRecordedAsCreditNote {
		if cn, err = s.recordRefundCreditNoteTx(ctx, tx, tenantID, inv, locked, card, refundToRecord{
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
	// The event carries the invoice as locked: the refund leaves it as it was
	// (ADR-131). It is sent once per refund, when its outcome is decided.
	if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentRefundedInStripe,
		domain.InvoiceWebhookData(inv, map[string]any{"refund": rec})); err != nil {
		return domain.StripeRefundRecordResult{}, domain.CreditNote{}, fmt.Errorf("enqueue %s: %w", domain.EventPaymentRefundedInStripe, err)
	}
	if s.audit != nil {
		if err := s.audit.LogInTx(ctx, tx, audit.Entry{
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
	}
	return domain.StripeRefundRecordResult{Refund: &rec, CreditNoteID: cn.ID}, cn, nil
}

// stripeRefundDecision is what decideStripeRefund picked for a refund whose
// outcome is decided now. retry asks Stripe to deliver the event again.
type stripeRefundDecision struct {
	outcome      domain.StripeRefundOutcome
	reviewReason domain.StripeRefundReviewReason
	retry        bool
}

// decideStripeRefund picks what a refund made in Stripe does once Stripe says
// how it ended (ADR-134). inv is the invoice as locked, existing its credit
// notes under the credit-note lock, card what can still go back to its card
// besides this refund, firstSeen the creation time of the first event
// Hardcount saw for the refund, usageUnread that the customer's usage not
// invoiced yet could not be read before the transaction. The first row that
// holds decides:
//
//	#   When                                                Outcome
//	1   the refund failed or was canceled                   not_refunded: no money moved
//	2   it has not succeeded yet                            awaiting. The caller passes only a
//	                                                        settled refund, so this is not reached;
//	                                                        without it such a refund could fall
//	                                                        through to row 11 and get a note
//	3   otherPayment: the invoice is voided, or the refund  other_payment
//	    is of another payment while the invoice is paid,
//	    or of the invoice's anomaly payment
//	4   the invoice is not paid                             a young refund (snap.Young) asks for
//	                                                        redelivery, since the payment may be
//	                                                        recorded in a moment; an old one is
//	                                                        flagged invoice_not_paid
//	5   its currency is not the invoice's                   flagged currency_mismatch
//	6   Hardcount first saw it late                         flagged seen_late
//	    (domain.StripeRefundSeenLate)
//	7   a note on the invoice has a card refund that        flagged credit_note_refund_failed: this
//	    failed (failedCardRefunds)                          refund may replace it, and only the
//	                                                        operator can say
//	8   it is more than the card has left (cardRoom)        flagged exceeds_card_refundable
//	9   it is more than the documents leave                 flagged exceeds_creditable
//	    (documentsRoom)
//	10  a top-up whose usage not invoiced yet could not     flagged credit_note_not_written: its note
//	    be read (usageUnread)                               could not work out the credit to take back
//	11  otherwise                                           credit_note; on a top-up the note also
//	                                                        takes back the credit the refund paid for
//
// Rows 4 to 10 flag the refund (at row 4, only once it is no longer young),
// and their order picks the reason the operator reads when more than one
// holds.
func decideStripeRefund(inv domain.Invoice, snap domain.StripeRefundSnapshot, firstSeen time.Time, existing []domain.CreditNote, card cardRoom, usageUnread bool) (stripeRefundDecision, error) {
	review := func(r domain.StripeRefundReviewReason) (stripeRefundDecision, error) {
		return stripeRefundDecision{outcome: domain.StripeRefundNeedsReview, reviewReason: r}, nil
	}
	paid := inv.PaidAndSucceeded()
	// A voided invoice was never paid, so even the payment it still names (a
	// charge that succeeded after the void) is another payment.
	own := snap.StripePaymentIntentID == inv.StripePaymentIntentID
	otherPayment := inv.Status == domain.InvoiceVoided || !own && (paid || snap.StripePaymentIntentID == inv.PaymentAnomalyPaymentIntentID)
	failed, _ := failedCardRefunds(existing)
	switch {
	case snap.Status.MovedNoMoney():
		return stripeRefundDecision{outcome: domain.StripeRefundNotRefunded}, nil
	case snap.Status != domain.StripeRefundSucceeded:
		return stripeRefundDecision{outcome: domain.StripeRefundAwaiting}, nil
	case otherPayment:
		return stripeRefundDecision{outcome: domain.StripeRefundOtherPayment}, nil
	case !paid && snap.Young:
		return stripeRefundDecision{retry: true}, nil
	case !paid:
		return review(domain.StripeRefundReviewInvoiceNotPaid)
	case !strings.EqualFold(snap.Currency, inv.Currency):
		return review(domain.StripeRefundReviewCurrencyMismatch)
	case domain.StripeRefundSeenLate(snap.CreatedAt, firstSeen):
		return review(domain.StripeRefundReviewSeenLate)
	case len(failed) > 0:
		return review(domain.StripeRefundReviewCreditNoteRefundFailed)
	}
	room, err := documentsRoom(inv, existing, card)
	if err != nil {
		return stripeRefundDecision{}, err
	}
	switch {
	case snap.AmountCents > card.refundable:
		return review(domain.StripeRefundReviewExceedsCardRefundable)
	case snap.AmountCents > room:
		return review(domain.StripeRefundReviewExceedsCreditable)
	case inv.BillingReason == domain.BillingReasonTopup && usageUnread:
		return review(domain.StripeRefundReviewCreditNoteNotWritten)
	}
	return stripeRefundDecision{outcome: domain.StripeRefundRecordedAsCreditNote}, nil
}

// stripeRefundCreditNoteReason is the reason a recorded note carries:
// "Refunded in Stripe", with Stripe's reason when the operator gave one.
func stripeRefundCreditNoteReason(stripeReason string) string {
	r := strings.TrimSpace(strings.ReplaceAll(stripeReason, "_", " "))
	if r == "" {
		return "Refunded in Stripe"
	}
	return "Refunded in Stripe: " + r
}

// refundToRecord is a refund made in Stripe as the note that records it
// takes it, from a refund webhook (decideAndRecord) or from the operator's
// create (createAndIssueLinked).
type refundToRecord struct {
	id          string
	amountCents int64
	status      domain.StripeRefundStatus
	reason      string // the note's reason
	// unbilledCents is the usage not invoiced yet, read before the
	// transaction: a note on a top-up counts it as credit already used.
	unbilledCents int64
	origin        string // who recorded it, for the audit rows
}

// The origin in the audit rows of a note that records a refund made in
// Stripe: Hardcount wrote it from Stripe's event, or an operator asked for it.
const (
	originRecorded = "stripe_refund"
	originLinked   = "stripe_refund_linked"
)

// recordRefundCreditNoteTx writes the credit note that records a refund made
// in Stripe, inserted and issued on tx so no draft is ever visible, and its
// audit rows. It is the one writer of such a note. The caller holds the
// invoice row, read locked and card under the credit-note lock, and has
// checked that the refund fits both.
func (s *Service) recordRefundCreditNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, locked LockedNotes, card cardRoom, refund refundToRecord) (domain.CreditNote, error) {
	cn, err := s.issueRefundNoteTx(ctx, tx, tenantID, inv, locked, card, refund)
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
		"credit_amount_cents": cn.CreditAmountCents,
		"origin":              refund.origin,
		"stripe_refund_id":    refund.id,
		"refund_status":       string(cn.RefundStatus),
	}); err != nil {
		return domain.CreditNote{}, err
	}
	return cn, nil
}

// issueRefundNoteTx works out and issues recordRefundCreditNoteTx's note. It
// has one line for the refund, tax included, with the tax split by splitNote.
// Its card refund is the whole of it, and is this refund, already made. On a
// top-up it also takes back the unused credit the refund paid for.
func (s *Service) issueRefundNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, locked LockedNotes, card cardRoom, refund refundToRecord) (domain.CreditNote, error) {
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
		hold, err := s.holdTopupGrantTx(ctx, tx, tenantID, inv, refund.unbilledCents)
		if err != nil {
			return domain.CreditNote{}, err
		}
		room, err := documentsRoom(inv, locked.notes, card)
		if err != nil {
			return domain.CreditNote{}, err
		}
		note.CreditTakenBackCents = hold.takesBackFor(amount, room)
	}
	line := domain.CreditNoteLineItem{
		Description:     "Refund made in Stripe (" + refund.id + ")",
		Quantity:        1,
		UnitAmountCents: amount,
		AmountCents:     amount,
	}
	return s.issueNoteTx(ctx, tx, tenantID, inv, locked, note, []domain.CreditNoteLineItem{line})
}

// unbilledForRefund reads, before RecordStripeRefund's transaction, the
// usage not invoiced yet of the customer whose top-up the refund is on: what
// a note on a top-up counts as credit already used. 0 for a refund on any
// other invoice. A read that fails is an error, never zero: the transaction
// then records a refund on a top-up without its note
// (credit_note_not_written), and finds the invoice again itself.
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

// refundInvoiceTx finds the invoice a refund made in Stripe is on: from its
// row, else from the credit note that holds it, else by its PaymentIntent.
// errs.ErrNotFound: no invoice holds it.
func (s *Service) refundInvoiceTx(ctx context.Context, tx *sql.Tx, snap domain.StripeRefundSnapshot) (string, error) {
	invoiceID, err := s.store.InvoiceForStripeRefundTx(ctx, tx, snap.StripeRefundID)
	if errors.Is(err, errs.ErrNotFound) {
		invoiceID, err = s.piInvoices.InvoiceForPaymentIntentTx(ctx, tx, snap.StripePaymentIntentID)
	}
	return invoiceID, err
}

// errUsageUnread answers an operator's action on a top-up whose note cannot
// be written because the usage not invoiced yet could not be read: nothing
// was written, and the same request can be sent again.
func errUsageUnread(err error) error {
	return errs.Unavailable("unbilled_usage_unavailable",
		"Hardcount could not read the customer's usage not invoiced yet, so it wrote nothing; try again in a moment.", err)
}

// applyNoteRefundStatusTx moves the refund status of the credit note holding
// stripeRefundID as domain.RefundMove allows for MoveByEvent, on tx, and
// writes its audit row only when the status moved: a repeated or late event
// writes none. found is false when no note holds the refund id.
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

// maxDismissNoteLen bounds the operator's note on a dismissed refund.
const maxDismissNoteLen = 1000

// DismissStripeRefund records that the operator handled a refund flagged for
// review outside Hardcount, with their note. Only a needs_review refund can
// be dismissed; the attention notice clears. The row and its audit row
// commit together. The refund is named by its Stripe id, on the invoice the
// caller names. It takes no invoice lock: its conditional update decides
// against the other writers (the rule at the top of this file).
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
	if s.audit != nil {
		if err := s.audit.LogInTx(ctx, tx, audit.Entry{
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
	}
	if err := tx.Commit(); err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	return row, nil
}

// ListStripeRefunds returns the refunds made in Stripe outside Hardcount on
// the invoice's payments, oldest first.
func (s *Service) ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	return s.store.ListStripeRefundsByInvoice(ctx, tenantID, invoiceID)
}

// StripeRefundsNeedingReview returns, for a page of invoices, the refund made
// in Stripe on each that a refunded_in_stripe notice would show (another
// notice can win), and how many are flagged: invoice id → both. The one
// shown is the newest flagged credit_note_not_written, whose note would take
// back the credit it paid for, else the newest flagged.
func (s *Service) StripeRefundsNeedingReview(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error) {
	return s.store.StripeRefundsNeedingReviewByInvoices(ctx, tenantID, invoiceIDs)
}

// linkedStripeRefund is a refund the operator links to the credit note they
// create (POST /v1/credit-notes with stripe_refund_id), checked against
// Stripe before the create. inv is the invoice as read for that check, before
// the note's transaction locks it.
type linkedStripeRefund struct {
	inv   domain.Invoice
	facts domain.StripeRefundFacts
}

// checkLinkedStripeRefund reads the refund an operator's create names from
// Stripe and checks it can be a note's card refund (checkStripeRefundFacts).
// The checks that read Hardcount's own records (no note holds it yet, its row
// allows it, it fits what the invoice has left) run under the credit-note
// lock in createAndIssueLinked.
func (s *Service) checkLinkedStripeRefund(ctx context.Context, tenantID string, input CreateInput) (*linkedStripeRefund, error) {
	if s.refundReader == nil {
		return nil, errs.InvalidState("Stripe is not connected, so a refund made in Stripe cannot be linked")
	}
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

// checkStripeRefundFacts is what a refund read from Stripe must be for the
// operator to link or attach it: a refund of the invoice's own payment, not
// made by Hardcount, succeeded (a pending one is recorded by Hardcount when
// it succeeds), in the invoice's currency.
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

// linkUnderLockTx checks, under the credit-note lock, that no note on the
// invoice holds the refund yet, and that its row, if any, is one the
// operator may still record. It returns the row to link once the note is
// issued, nil when there is none. It reads the row after the invoice row
// lock, as the rule at the top of this file asks.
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

// linkableRow refuses a refund row that a credit note on invoiceID cannot
// record. It allows only a row recorded against invoiceID whose outcome is
// StripeRefundNeedsReview or StripeRefundDismissed.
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

// linkedRefundFits refuses a refund the operator records that is more than
// the invoice's documents leave (documentsRoom), or more than its card
// payment has left to refund (cardRoom). RecordStripeRefund flags such a
// refund instead (decideStripeRefund).
func linkedRefundFits(inv domain.Invoice, amount int64, notes []domain.CreditNote, card cardRoom) error {
	room, err := documentsRoom(inv, notes, card)
	if err != nil {
		return err
	}
	money := func(cents int64) string { return moneyText(cents, inv.Currency) }
	switch {
	case amount > room:
		credited := inv.TotalAmountCents - room - card.StripeCents
		err = errs.Invalid("stripe_refund_id", fmt.Sprintf(
			"this refund (%s) is more than the invoice has left to credit (%s): %s invoiced, %s already credited by credit notes, %s by refunds made in Stripe that no credit note holds",
			money(amount), money(max(room, 0)), money(inv.TotalAmountCents), money(credited), money(card.StripeCents)))
	case amount > card.refundable:
		err = errs.Invalid("stripe_refund_id", fmt.Sprintf(
			"this refund (%s) is more than the card payment has left to refund (%s): %s paid by card, %s already refunded by credit notes, %s by refunds made in Stripe that no credit note holds",
			money(amount), money(card.refundable), money(inv.AmountPaidCents), money(card.NotesCents), money(card.StripeCents)))
	default:
		return nil
	}
	return withFailedCardRefundWay(err, notes)
}

// createAndIssueLinked records, in one transaction, the refund made in Stripe
// an operator names (POST /v1/credit-notes): the note is written as
// Hardcount's own recording writes it (recordRefundCreditNoteTx), and the
// refund's flagged row, if there is one, is marked recorded by it. A draft
// holding a refund id could not be voided, and a failed issue would leave the
// row saying recorded, so all of it commits together or not at all.
//
// Locks: the invoice row FOR NO KEY UPDATE, then the credit-note lock, as
// RecordStripeRefund takes them; the refund's row is read after them. After
// the commit, runPostIssueExternalLegs makes no refund call (the note holds
// the refund id) and runs the tax reversal.
func (s *Service) createAndIssueLinked(ctx context.Context, tenantID string, input CreateInput, link *linkedStripeRefund) (domain.CreditNote, error) {
	// On a top-up the note takes back the credit the refund paid for, which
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
	inv, err := s.invoices.LockForCreditNoteTx(ctx, tx, tenantID, input.InvoiceID)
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
	// A refund a note already records is refused as such, before the amounts
	// that note now fills.
	row, err := s.linkUnderLockTx(ctx, tx, inv.ID, link.facts.ID, locked.notes)
	if err != nil {
		return domain.CreditNote{}, err
	}
	card, err := s.cardRoomTx(ctx, tx, inv, link.facts.ID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if err := linkedRefundFits(inv, link.facts.AmountCents, locked.notes, card); err != nil {
		return domain.CreditNote{}, err
	}
	cn, err := s.recordRefundCreditNoteTx(ctx, tx, tenantID, inv, locked, card, refundToRecord{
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
	return s.runPostIssueExternalLegs(ctx, tenantID, cn, inv)
}

// blockedAction words refundBlockedByStripeRefund's refusal for the action it
// guards: what to do once the refund made in Stripe is settled or decided.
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

// refundBlockedByStripeRefund guards Retry refund, "returned another way" and
// an unused credit refund against refunding a customer twice (ADR-134): while
// the invoice has a refund made in Stripe that is not settled yet (flagged
// for review, or still in flight), the operator may have refunded by hand
// what the action would send. The action is refused until that refund is
// recorded, attached to a note, or dismissed.
//
// tx is the caller's transaction when it holds the credit-note lock, so the
// read takes no second connection under it; nil reads on one of its own.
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
// issued credit note whose own Hardcount refund failed (POST
// /v1/credit-notes/{id}/attach-stripe-refund): the operator refunded by hand
// what the note's refund was for. The refund is read from Stripe first and
// must be of the invoice's payment, not made by Hardcount, succeeded, and of
// exactly the note's refund amount. Under the invoice row lock and the
// credit-note lock, no note may hold it yet, and its row, read after them,
// must be flagged or dismissed if there is one; the note then holds the
// refund (CAS on the failed refund it held), its row is marked recorded, and
// the audit row is written, in one transaction. No new note, no second tax
// reversal (the note reversed its tax when it was issued), no Stripe call.
// Hardcount never matches a refund to a note by amount by itself.
func (s *Service) AttachStripeRefund(ctx context.Context, tenantID, creditNoteID, stripeRefundID string) (domain.CreditNote, error) {
	stripeRefundID = strings.TrimSpace(stripeRefundID)
	if stripeRefundID == "" {
		return domain.CreditNote{}, errs.Required("stripe_refund_id")
	}
	if s.refundReader == nil {
		return domain.CreditNote{}, errs.InvalidState("Stripe is not connected, so a refund made in Stripe cannot be attached")
	}
	cn, err := s.store.Get(ctx, tenantID, creditNoteID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// The attach row of domain.RefundMove, with the operator's words, before
	// the store's guarded write.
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
	if _, err := s.invoices.LockForCreditNoteTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
		return domain.CreditNote{}, fmt.Errorf("lock invoice: %w", err)
	}
	if err := s.store.LockInvoiceTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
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
