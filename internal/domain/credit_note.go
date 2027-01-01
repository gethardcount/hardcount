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
	// RefundUnknown: nobody knows whether the customer was refunded. Hardcount
	// sent the request, or is about to, and has no clear answer. No Stripe
	// status means this. Retry refund settles it: it looks for the refund at
	// Stripe, and then sends the request again with the same idempotency key.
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

// RefundMove reports whether by may change refund_status from one value to
// another. Every write of the status follows this table. A change to the same
// value is not one; callers test that first.
//
//	issue   from none, pending or unknown: anything; succeeded only to
//	        failed (a bank can reject a refund later); failed nowhere
//	retry   anything: Retry refund has just read it from Stripe
//	event   none to pending; none or pending to succeeded; none, pending
//	        or succeeded to failed. Events come in any order, so failed
//	        is final, and unknown waits for Retry refund
//	claim   failed or pending to unknown
//	mark    failed to none
//	attach  failed to succeeded, with the new refund's ID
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

// RefundMovesInto lists the statuses that by may change to to, for the WHERE
// of a write: refund_status = ANY(...).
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
	// RevokedCreditCents is how much of a top-up's credit this note took back
	// (ADR-080), and 0 on any other note. It is a column of its own, so
	// auditors can add it up against the grants.
	RevokedCreditCents int64 `json:"revoked_credit_cents,omitempty"`
	// ReturnedByBank is true on the note that records a lost dispute on a
	// top-up's payment (invoice_disputes.credit_note_id). The bank gave that
	// money back, and every place that shows the note says so.
	ReturnedByBank bool `json:"returned_by_bank"`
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
	// RefundAttemptSeq is part of Retry refund's idempotency key
	// (hardcount_cn_<id>_r<seq>). It moves when Stripe's answer to a request
	// is saved, and when the operator marks the refund as paid back another
	// way than by card. A write that read an older value is skipped. It is
	// never sent to API callers.
	RefundAttemptSeq int64 `json:"-"`
	// BillToSnapshot and SupplierSnapshot are the buyer and the seller as they
	// were when the note was issued (ADR-109). They are nil on a note voided
	// before that and on one from before migration 0177, and those print
	// today's details.
	BillToSnapshot   *DocumentBillTo   `json:"bill_to_snapshot,omitempty"`
	SupplierSnapshot *DocumentSupplier `json:"supplier_snapshot,omitempty"`
	// TaxTransactionID is the tax provider's ID of the note's tax reversal
	// (Stripe: tx_…). It is empty until the reversal is saved, and when there
	// is nothing to reverse, because no provider recorded the invoice's tax.
	TaxTransactionID string `json:"tax_transaction_id,omitempty"`
	// TaxReversalPending is true while an issued note's tax still has to be
	// reversed at Stripe. Issuing the note sets it when it has an amount and
	// Stripe Tax calculated or recorded the invoice, and saving the reversal
	// clears it.
	//
	// The reversal is a call to Stripe after the note is issued. Usually that
	// is in the same request. It is later when the call fails, or when the
	// invoice's own tax is not recorded yet; RetryPendingCreditNoteTaxReversal
	// then does it (ADR-061, ADR-062). If the invoice's tax is never recorded
	// this stays true, and nothing needs reversing.
	TaxReversalPending bool `json:"tax_reversal_pending"`
	// TaxLines is how the note's tax is divided over the invoice's tax lines
	// at Stripe. It is worked out when the note is made, and sent as its
	// reversal. It is nil on a note that is not reversed line by line
	// (TaxReversalMode). The API does not show it.
	TaxLines []CreditNoteTaxLine `json:"-"`
	// TaxReversalError is why the last try to reverse the tax failed. Saving
	// the reversal clears it, and TaxReversalNextTryAt too.
	TaxReversalError string `json:"tax_reversal_error,omitempty"`
	// TaxReversalNextTryAt is when the reversal is tried again after it
	// failed. Nil means on the next run.
	TaxReversalNextTryAt *time.Time     `json:"-"`
	Metadata             map[string]any `json:"metadata,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	// RecordedAt is when the row was really written, while CreatedAt is the
	// time of the action (ADR-104). It is nil on rows from before migration
	// 0164.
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

// TaxReversalMode says how the note's tax is reported to Stripe Tax: line by
// line when it has TaxLines, and as one amount when it has none and a reversal
// is due or done. linesApply in package creditnote decides which notes have
// lines.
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
	ID           string `json:"id"`
	CreditNoteID string `json:"credit_note_id"`
	TenantID     string `json:"tenant_id,omitempty"`
	// InvoiceLineItemID is the invoice line a line of an older note credits.
	// Nothing writes it now.
	InvoiceLineItemID string    `json:"invoice_line_item_id,omitempty"`
	Description       string    `json:"description"`
	Quantity          int64     `json:"quantity"`
	UnitAmountCents   int64     `json:"unit_amount_cents"`
	AmountCents       int64     `json:"amount_cents"`
	CreatedAt         time.Time `json:"created_at"`
}

// UnusedCreditRefundPreview is what refunding a paid top-up's unused credit
// would do (GET /v1/invoices/{id}/unused-credit), worked out by the refund's
// own steps.
type UnusedCreditRefundPreview struct {
	Currency string `json:"currency"`
	// UnusedCreditCents is the credit from this top-up that the customer can
	// still use: what is left of its grant, less the usage not invoiced yet.
	UnusedCreditCents int64 `json:"unused_credit_cents"`
	// RefundCents is the cash for all the unused credit, or for the credit
	// asked for, at the price paid, but no more than the payment has left.
	RefundCents int64 `json:"refund_cents"`
	// TakesAll is true when that refund returns the last of the payment, so
	// it takes all the unused credit.
	TakesAll   bool `json:"takes_all"`
	PaidByCard bool `json:"paid_by_card"`
	// PaidOutOfBand is the destination the preview proposes, which the
	// dashboard sends with the request: true when the card cannot take the
	// refund, so the operator pays it back outside Stripe.
	PaidOutOfBand bool `json:"paid_out_of_band"`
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
