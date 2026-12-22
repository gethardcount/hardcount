package creditnote

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// LockedNotes is an invoice's credit notes, voided ones too, as LockNotesTx
// read them under the invoice's credit-note lock. The lock ends with the
// transaction, so the value is good for one insert on that transaction. The
// insert refuses an empty value, or one for another invoice than the note's.
// It does not check the transaction.
type LockedNotes struct {
	invoiceID string
	notes     []domain.CreditNote
}

// mustBeFor refuses a value LockNotesTx did not make, or made for another
// invoice than the one a note is on.
func (l LockedNotes) mustBeFor(invoiceID string) error {
	if l.invoiceID == "" || l.invoiceID != invoiceID {
		return fmt.Errorf("insert a credit note on invoice %q with the credit-note lock of invoice %q: call LockNotesTx for the note's invoice first", invoiceID, l.invoiceID)
	}
	return nil
}

type Store interface {
	// LockNotesTx takes the invoice's credit-note lock and its row FOR KEY
	// SHARE on the caller's tx, held to commit, and returns the invoice's
	// notes read under them.
	LockNotesTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) (LockedNotes, error)
	// InsertNoteTx numbers a note and inserts it with its lines, on the tx
	// that LockNotesTx returned locked on. It refuses a locked that is empty
	// or names another invoice than the note's.
	InsertNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, locked LockedNotes, numbers NumberGenerator, cn domain.CreditNote, lines []domain.CreditNoteLineItem) (domain.CreditNote, error)
	// ListPendingCreditNoteTaxReversal returns issued credit notes that still
	// owe their upstream tax reversal (tax_reversal_pending), whose invoice
	// has a tax transaction to reverse against and whose next try has come,
	// cross-tenant + scoped by livemode, for RetryPendingCreditNoteTaxReversal.
	ListPendingCreditNoteTaxReversal(ctx context.Context, batch int, livemode bool) ([]domain.CreditNote, error)
	// InvoiceTaxRecordTx reads the invoice's Stripe Tax record on the
	// caller's tx, under its credit-note lock: a note's split is worked out
	// from it (splitNote).
	InvoiceTaxRecordTx(ctx context.Context, tx *sql.Tx, invoiceID string) (domain.InvoiceTaxRecord, error)
	// LockInvoiceTx takes the invoice's credit-note lock on the caller's tx,
	// held to commit.
	LockInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) error
	// CardRefundsTx reads what has gone or may still go back to the card
	// that paid the invoice (domain.CardRefundsSQL), leaving out the refund
	// made in Stripe exceptRefundID, on the caller's tx under its
	// credit-note lock.
	CardRefundsTx(ctx context.Context, tx *sql.Tx, invoiceID, exceptRefundID string) (CardRefunds, error)
	// ReturnRefundAnotherWayTx moves an issued note's failed card refund to
	// out_of_band, as a CAS on the refund amount read; false when it moved.
	ReturnRefundAnotherWayTx(ctx context.Context, tx *sql.Tx, creditNoteID string, refundCents int64) (bool, error)
	// ClaimRefundForRetry moves an issued note's card refund from status to
	// unknown with key, while its status, refund id and counter are the ones
	// read; false otherwise.
	ClaimRefundForRetry(ctx context.Context, tenantID, creditNoteID, refundID string, status domain.RefundStatus, seq int64, key string) (bool, error)
	// BeginTx opens the RLS-scoped coordinator tx a note's create-and-issue
	// owns (ADR-056/061): the note, its issue and its money effect commit
	// together.
	BeginTx(ctx context.Context, tenantID string) (*sql.Tx, error)
	Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error)
	List(ctx context.Context, filter ListFilter) ([]domain.CreditNote, error)
	// InvoiceSums adds up the issued credit notes on one invoice, in one query
	// with no page limit.
	InvoiceSums(ctx context.Context, tenantID, invoiceID string) (InvoiceSums, error)
	// ListIssuedByInvoice returns every issued credit note on one invoice,
	// newest first, with no page limit: the invoice PDF prints each one.
	ListIssuedByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
	// Count counts the credit notes the filter matches, ignoring its limit
	// and offset (the list's total).
	Count(ctx context.Context, filter ListFilter) (int, error)
	// Stats counts every credit note in the tenant and mode by status, and
	// sums the issued notes' money per currency (GET /v1/credit-notes/stats).
	Stats(ctx context.Context, tenantID string) (Stats, error)
	// NOTE: there is deliberately NO unguarded UpdateStatus on this interface.
	// Every status write is a CAS (TransitionStatus*) so an audit row can only
	// evidence a flip that provably happened (ADR-090).
	//
	// TransitionStatusTx is a compare-and-swap status flip on the caller's
	// coordinator tx: it succeeds (won=true) only if the credit note is
	// currently in `from`, and commits with the note's insert and its other
	// writes. reverseTax false issues the note without marking it as owing a
	// tax reversal: a lost dispute's note, which reverses no tax.
	TransitionStatusTx(ctx context.Context, tx *sql.Tx, tenantID, id string, from, to domain.CreditNoteStatus, reverseTax bool) (bool, error)
	// UpdateRefundStatusAudited writes a credit note's refund status by the
	// rules on RefundStatusWrite. A non-nil emit runs in the same
	// transaction, also when the rules leave the row as it was, and gets:
	//   - the row after the write;
	//   - the refund status before it, read under the row lock;
	//   - whether the row changed.
	// The caller decides what to audit (ADR-090).
	UpdateRefundStatusAudited(ctx context.Context, tenantID, id string, w RefundStatusWrite, emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error) error
	// SetTaxTransaction persists the reversal transaction id returned by
	// the tax provider once the note is issued.
	SetTaxTransaction(ctx context.Context, tenantID, id string, taxTransactionID string) error
	// SetTaxReversalPending writes the tax-reversal marker on its own. Issuing
	// sets it and SetTaxTransaction clears it; this is for the sweep to clear
	// a marker on a note with nothing to reverse.
	SetTaxReversalPending(ctx context.Context, tenantID, id string, pending bool) error
	// RecordTaxReversalFailure keeps a failed reversal try's message and the
	// time of the next try, while the reversal is still owed.
	RecordTaxReversalFailure(ctx context.Context, tenantID, id, message string, next time.Time) error
	ListLineItems(ctx context.Context, tenantID, creditNoteID string) ([]domain.CreditNoteLineItem, error)

	// The methods below serve refunds made in Stripe outside Hardcount
	// (ADR-134): their invoice_stripe_refunds rows, and the credit notes
	// that hold them.

	// InvoiceForStripeRefundTx returns the invoice a refund already belongs
	// to: the one its row names, else the one whose credit note holds it.
	// errs.ErrNotFound when neither exists.
	InvoiceForStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (string, error)
	// StripeRefundTx reads the refund's row on tx; found is false when there
	// is none. It takes no lock: every writer of the row but Dismiss reads it
	// after locking the refund's invoice row (the rule in
	// service_stripe_refund.go).
	StripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (row domain.InvoiceStripeRefund, found bool, err error)
	// CreditNoteByStripeRefundTx returns the credit note holding the refund
	// id, if any.
	CreditNoteByStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (cn domain.CreditNote, found bool, err error)
	// ListByInvoiceTx lists every credit note on the invoice on tx. A caller
	// that checks what the invoice has left holds its credit-note lock.
	ListByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error)
	InsertStripeRefundTx(ctx context.Context, tx *sql.Tx, tenantID string, row domain.InvoiceStripeRefund) (domain.InvoiceStripeRefund, error)
	// UpdateStripeRefundSnapshotTx writes a newer snapshot's status, reason,
	// failure reason and event onto the row. The outcome never changes here.
	UpdateStripeRefundSnapshotTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot) (domain.InvoiceStripeRefund, error)
	// DecideStripeRefundTx writes the outcome of an awaiting row, decided on
	// a later event, with that event's snapshot.
	DecideStripeRefundTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot, outcome domain.StripeRefundOutcome, reason domain.StripeRefundReviewReason, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// AttachStripeRefundTx makes a refund made in Stripe the card refund of
	// an issued credit note whose own refund failed. attached is false when
	// the note's refund id or status moved since the caller read it.
	AttachStripeRefundTx(ctx context.Context, tx *sql.Tx, creditNoteID, priorRefundID, stripeRefundID string, status domain.RefundStatus) (attached bool, err error)
	// LinkStripeRefundTx marks a needs_review or dismissed row as recorded by
	// the credit note.
	LinkStripeRefundTx(ctx context.Context, tx *sql.Tx, id, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// DismissStripeRefundTx marks a needs_review row as handled outside
	// Hardcount.
	DismissStripeRefundTx(ctx context.Context, tx *sql.Tx, id, note string, at time.Time) (domain.InvoiceStripeRefund, error)
	// ApplyRefundWebhookStatusTx moves the refund status of the note holding
	// the refund id as an event may (domain.RefundMove), on the caller's tx.
	// found is false when no credit note holds the refund id; flipped says
	// whether the status moved.
	ApplyRefundWebhookStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus) (cn domain.CreditNote, flipped, found bool, err error)
	ListStripeRefundsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	ListStripeRefundsByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	// StripeRefundsNeedingReviewByInvoices returns, for a page of invoices,
	// the needs_review refund a refunded_in_stripe notice would show on each
	// (another notice can win) and how many are flagged: invoice id → both.
	StripeRefundsNeedingReviewByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error)
}

// Stats is the Credit Notes page's header, tabs and stat cards. The page used
// to compute them from the rows it had loaded, at most 100 and only the open
// tab's status, so past 100 notes every figure was short (E12).
type Stats struct {
	IssuedCount int `json:"issued_count"`
	VoidedCount int `json:"voided_count"`
	// ByCurrency has one entry per currency with an issued note, the
	// tenant's default currency first. Money is never added across
	// currencies.
	ByCurrency []CurrencyStats `json:"by_currency"`
}

// CurrencyStats sums the issued credit notes in one currency. Voided notes
// moved no money and are left out.
type CurrencyStats struct {
	Currency   string `json:"currency"`
	TotalCents int64  `json:"total_cents"`
	// RefundedCents counts only refund legs whose refund succeeded. A
	// refund amount is an instruction to move cash; refund_status says
	// whether it moved. Failed legs are their own figure, and every other
	// leg (pending at Stripe, an unclear answer, a result never recorded)
	// is pending: not confirmed yet.
	RefundedCents      int64 `json:"refunded_cents"`
	RefundPendingCents int64 `json:"refund_pending_cents"`
	RefundFailedCents  int64 `json:"refund_failed_cents"`
	CreditedCents      int64 `json:"credited_cents"`
	OutOfBandCents     int64 `json:"out_of_band_cents"`
}

// InvoiceSums is what the credit notes on one invoice add up to, in minor
// units of the invoice's currency.
type InvoiceSums struct {
	// IssuedCents is the total of the issued notes, each of which reversed
	// its own share of the invoice's tax.
	IssuedCents int64
}

// RefundNeedsAttention is the list's refund_status value for the notes whose
// refund needs an operator: it is a filter, not a refund status.
const RefundNeedsAttention = "needs_attention"

type ListFilter struct {
	TenantID   string
	InvoiceID  string
	CustomerID string
	Status     string
	// RefundStatus filters by the Stripe refund leg. Exact match, except
	// RefundNeedsAttention → domain.CreditNoteRefundNeedsAttentionSQL (the
	// dashboard "refunds need attention" alert links here).
	RefundStatus string
	Limit        int
	Offset       int
	Sort         string // closed allow-list (validated in store); empty defaults to created_at
	SortDir      string // "asc" or "desc"; empty defaults to desc
}
