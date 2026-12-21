package domain

import (
	"encoding/json"
	"time"
)

// CreditNoteStatus is a credit note's status: draft, issued or voided.
type CreditNoteStatus string

const (
	CreditNoteDraft  CreditNoteStatus = "draft"
	CreditNoteIssued CreditNoteStatus = "issued"
	CreditNoteVoided CreditNoteStatus = "voided"
)

// RefundStatus is the state of a credit note's card refund.
type RefundStatus string

const (
	RefundNone      RefundStatus = "none"
	RefundPending   RefundStatus = "pending"
	RefundSucceeded RefundStatus = "succeeded"
	RefundFailed    RefundStatus = "failed"
	// RefundUnknown: Hardcount sent a refund request, or is about to (Retry
	// refund's claim), and has no answer recorded: the call got no clear
	// answer (a timeout, a network error, a Stripe 5xx, a key already in use
	// or a rate limit), so the customer may or may not have been refunded.
	// No Stripe status maps to it. Retry refund settles it: it looks for the
	// refund at Stripe, then resends the request under the same idempotency
	// key.
	RefundUnknown RefundStatus = "unknown"
)

// RefundMover is who moves a credit note's refund_status.
type RefundMover int

const (
	MoveByIssue  RefundMover = iota // the write of Stripe's answer to the note's first refund request
	MoveByRetry                     // Retry refund, recording what it read, adopted, or was answered
	MoveByEvent                     // a refund event for the refund the note holds
	MoveByClaim                     // Retry refund, just before it sends a new request
	MoveByMark                      // the operator returned the money another way
	MoveByAttach                    // the operator put a refund made in Stripe in place of the failed one
)

// RefundMove reports whether by may move refund_status from one value to
// another. It is the one table of the status's moves. The event, mark and
// attach writes take their WHERE from it (RefundMovesInto);
// UpdateRefundStatusAudited checks it when the refund id stays the same;
// the claim compares the exact status its press read. A move to the same
// value is no move; callers test that first.
//
//	issue   from none, pending or unknown: anything; succeeded only to failed
//	        (a bank can reject a refund that succeeded); failed nowhere
//	retry   anything: a status Retry refund has just read from Stripe
//	event   none to pending; none or pending to succeeded; none, pending or
//	        succeeded to failed. Events come in any order, so failed is
//	        final, and unknown waits for Retry refund
//	claim   failed or pending to unknown
//	mark    failed to none
//	attach  failed to succeeded, naming the new refund
func RefundMove(from, to RefundStatus, by RefundMover) bool {
	switch by {
	case MoveByIssue:
		return from != RefundFailed && (from != RefundSucceeded || to == RefundFailed)
	case MoveByRetry:
		return true
	case MoveByEvent:
		switch to {
		case RefundPending:
			return from == RefundNone
		case RefundSucceeded:
			return from == RefundNone || from == RefundPending
		case RefundFailed:
			return from == RefundNone || from == RefundPending || from == RefundSucceeded
		}
	case MoveByClaim:
		return to == RefundUnknown && (from == RefundFailed || from == RefundPending)
	case MoveByMark:
		return from == RefundFailed && to == RefundNone
	case MoveByAttach:
		return from == RefundFailed && to == RefundSucceeded
	}
	return false
}

// RefundMovesInto lists, as text, the statuses by may move refund_status from
// into to: a store write's condition, refund_status = ANY(...).
func RefundMovesInto(to RefundStatus, by RefundMover) []string {
	var from []string
	for _, s := range []RefundStatus{RefundNone, RefundPending, RefundSucceeded, RefundFailed, RefundUnknown} {
		if s != to && RefundMove(s, to, by) {
			from = append(from, string(s))
		}
	}
	return from
}

// CreditNote is a credit note on an invoice.
type CreditNote struct {
	ID                   string           `json:"id"`
	TenantID             string           `json:"tenant_id,omitempty"`
	InvoiceID            string           `json:"invoice_id"`
	CustomerID           string           `json:"customer_id"`
	CreditNoteNumber     string           `json:"credit_note_number"`
	Status               CreditNoteStatus `json:"status"`
	Reason               string           `json:"reason"`
	SubtotalCents        int64            `json:"subtotal_cents"`
	TaxAmountCents       int64            `json:"tax_amount_cents"`
	TotalCents           int64            `json:"total_cents"`
	RefundAmountCents    int64            `json:"refund_amount_cents"`
	CreditAmountCents    int64            `json:"credit_amount_cents"`
	OutOfBandAmountCents int64            `json:"out_of_band_amount_cents"`
	// CreditTakenBackCents is how much commit credit this credit note took back
	// (ADR-080). It is 0 on every credit note not on a top-up. It is a real
	// column, not metadata, so auditors can reconcile grant.cn_retired_cents ==
	// SUM(cn.commit_retired_cents).
	CreditTakenBackCents int64 `json:"credit_taken_back_cents,omitempty"`
	// ReturnedByBank marks the note that records a dispute the customer's
	// bank won on a top-up's payment (invoice_disputes.credit_note_id): its
	// out-of-band money is the bank's, and the customer's documents say so.
	ReturnedByBank bool `json:"-"`
	// ReturnedAnotherWayAt is when the operator marked the note's failed card
	// refund as returned another way, which moved it to out_of_band. Nil on
	// every other note.
	ReturnedAnotherWayAt *time.Time   `json:"returned_another_way_at,omitempty"`
	Currency             string       `json:"currency"`
	IssuedAt             *time.Time   `json:"issued_at,omitempty"`
	VoidedAt             *time.Time   `json:"voided_at,omitempty"`
	RefundStatus         RefundStatus `json:"refund_status"`
	StripeRefundID       string       `json:"stripe_refund_id,omitempty"`
	// RecordedFromStripe marks a credit note whose card refund is a refund
	// someone made in Stripe outside Hardcount: recorded from its webhook,
	// linked by the operator at create, or attached in place of a failed
	// refund. StripeRefundID names the refund.
	RecordedFromStripe bool `json:"recorded_from_stripe"`
	// RefundUnknownKey is the idempotency key of the refund request whose
	// result is unknown. It is set exactly while RefundStatus is
	// RefundUnknown, and Retry refund resends that request with it. It is
	// internal and never sent to API callers.
	RefundUnknownKey string `json:"-"`
	// RefundAttemptSeq seeds Retry refund's idempotency key
	// (hardcount_cn_<id>_r<seq>). The write that records Stripe's answer to
	// a refund request moves it, and so does marking the refund returned
	// another way. Retry refund's writes and the issue-time
	// request's write are skipped when it moved since their read. It is
	// internal and never sent to API callers.
	RefundAttemptSeq int64 `json:"-"`
	// BillToSnapshot and SupplierSnapshot are the buyer and seller details
	// this credit note was issued with (ADR-109). They are taken from the
	// live customer and company rows in the transaction that issued it. They
	// are nil on a note voided before it was issued and on credit notes
	// issued before migration 0177, and both of those render from the live
	// rows.
	BillToSnapshot   *DocumentBillTo   `json:"bill_to_snapshot,omitempty"`
	SupplierSnapshot *DocumentSupplier `json:"supplier_snapshot,omitempty"`
	// TaxTransactionID is the id of the reversal transaction that the tax
	// provider returns when Issue succeeds (for Stripe, tx_xxx for the
	// negative tax_transaction). It is empty until the reversal is stored
	// (SetTaxTransaction). It is also empty when the invoice has no upstream tax state to
	// reverse: the provider is manual or none, or the invoice is a legacy one
	// from before invoice.tax_transaction_id.
	TaxTransactionID string `json:"tax_transaction_id,omitempty"`
	// TaxReversalPending marks an issued credit note that still owes its
	// upstream tax reversal. The statement that issues the note sets it, for
	// a note with an amount on an invoice Stripe Tax calculated or recorded
	// (with or without tax); the write
	// that stores the reversal's transaction clears it. The reversal is a Stripe
	// call made after the issue commit, so the flag is true from the commit
	// until that call succeeds: normally within the same request, longer if
	// the call fails, the process stops first, or the invoice's own tax
	// transaction is not recorded yet. RetryPendingCreditNoteTaxReversal
	// makes the reversal for marked notes with the per-note
	// hardcount_tax_rev_<cn.ID> key (ADR-061, ADR-062). A note whose invoice
	// never gets a tax transaction (its tax commit never succeeds) stays
	// marked: nothing was reported, so nothing is reversed.
	TaxReversalPending bool `json:"tax_reversal_pending"`
	// TaxLines is the note's split over the invoice's Stripe Tax lines,
	// fixed when the note is built and sent as its reversal. It is nil on a
	// note that is not reversed line by line (TaxReversalMode). The API does
	// not show it.
	TaxLines []CreditNoteTaxLine `json:"-"`
	// TaxReversalError is the message of the last failed try of the note's
	// reversal, kept while the reversal is still owed. The write that stores
	// the reversal clears it, with TaxReversalNextTryAt.
	TaxReversalError string `json:"tax_reversal_error,omitempty"`
	// TaxReversalNextTryAt is when the reversal sweep takes the note again
	// after a failed try. Nil: on its next run.
	TaxReversalNextTryAt *time.Time     `json:"-"`
	Metadata             map[string]any `json:"metadata,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	// RecordedAt is the real-world instant this row was inserted (ADR-104,
	// Invariant A); CreatedAt is the action's instant. It is nil on rows
	// created before migration 0164, which were never backfilled.
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// CreditNoteTaxLine is the part of one invoice tax line a credit note gives
// back (domain.TaxTransactionLine), in Stripe's terms.
type CreditNoteTaxLine struct {
	// LineID is the invoice tax line's Stripe id (tax_li_…).
	LineID  string `json:"line_id"`
	LineRef string `json:"line_ref"`
	// AmountCents is Stripe's amount: the net on a tax-exclusive line, the
	// gross on a tax-inclusive one.
	AmountCents int64 `json:"amount_cents"`
	TaxCents    int64 `json:"tax_cents"`
}

// How a credit note's tax reaches Stripe Tax (CreditNote.TaxReversalMode).
const (
	// TaxReversalLines: the note's own split, line by line (TaxLines).
	TaxReversalLines = "lines"
	// TaxReversalFlat: the note's total; Stripe splits it itself, so its
	// tax can differ from the note's by a few cents.
	TaxReversalFlat = "flat"
	// TaxReversalNone: nothing is reported to a tax provider.
	TaxReversalNone = "none"
)

// TaxReversalMode says how the note's tax reaches Stripe Tax. A note with a
// split goes line by line. A note that owes or made a reversal without one
// goes as a flat amount; the creditnote package's linesApply says which
// notes get a split.
func (cn CreditNote) TaxReversalMode() string {
	switch {
	case len(cn.TaxLines) > 0:
		return TaxReversalLines
	case cn.TaxReversalPending || cn.TaxTransactionID != "":
		return TaxReversalFlat
	}
	return TaxReversalNone
}

// MarshalJSON adds tax_reversal_mode, which the dashboard reads to say how
// the note's tax was reported.
func (cn CreditNote) MarshalJSON() ([]byte, error) {
	type fields CreditNote // no MarshalJSON, so no recursion
	return json.Marshal(struct {
		fields
		TaxReversalMode string `json:"tax_reversal_mode"`
	}{fields(cn), cn.TaxReversalMode()})
}

// CreditNoteLineItem is one line of a credit note.
type CreditNoteLineItem struct {
	ID                string    `json:"id"`
	CreditNoteID      string    `json:"credit_note_id"`
	TenantID          string    `json:"tenant_id,omitempty"`
	InvoiceLineItemID string    `json:"invoice_line_item_id,omitempty"`
	Description       string    `json:"description"`
	Quantity          int64     `json:"quantity"`
	UnitAmountCents   int64     `json:"unit_amount_cents"`
	AmountCents       int64     `json:"amount_cents"`
	CreatedAt         time.Time `json:"created_at"`
}

// UnusedCreditRefundAsk is how much unused credit a refund of a paid top-up
// takes back, in the refund body's words: all of it (AllUnusedCredit), or
// CreditCents.
type UnusedCreditRefundAsk struct {
	AllUnusedCredit bool
	CreditCents     int64
}

// UnusedCreditRefundPreview is what refunding a paid top-up's unused credit
// would do (GET /v1/invoices/{id}/unused-credit), worked out by the refund's
// own steps.
type UnusedCreditRefundPreview struct {
	Currency string `json:"currency"`
	// UnusedCreditCents is the credit the customer can still spend from the
	// top-up: what is left of its grant, less the usage not invoiced yet.
	UnusedCreditCents int64 `json:"unused_credit_cents"`
	// RefundCents is the cash for all the unused credit, or for the credit
	// asked for, at the price paid.
	RefundCents int64 `json:"refund_cents"`
	// TakesAll is true when that refund returns the last of the payment, so
	// it takes all the unused credit.
	TakesAll bool `json:"takes_all"`
	// RoomCents is what the payment's documents still allow to return.
	RoomCents int64 `json:"room_cents"`
	// CardCents is what the card can still take; 0 without a card payment
	// or after a lost dispute.
	CardCents  int64 `json:"card_cents"`
	PaidByCard bool  `json:"paid_by_card"`
	// RefundAmountCents and OutOfBandAmountCents are the split the preview
	// proposes, which the dashboard sends with the request: the card gets
	// RefundCents up to CardCents, and the rest is returned another way.
	RefundAmountCents    int64 `json:"refund_amount_cents"`
	OutOfBandAmountCents int64 `json:"out_of_band_amount_cents"`
	// AlreadyReturnedCents is what earlier notes and refunds made in Stripe
	// that no note holds already returned on the payment.
	AlreadyReturnedCents int64 `json:"already_returned_cents"`
	// Refused is set when the refund would refuse, with its code and sentence.
	Refused *PreviewRefusal `json:"refused,omitempty"`
}

// PreviewRefusal is a refusal a preview reports instead of answering it.
type PreviewRefusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
