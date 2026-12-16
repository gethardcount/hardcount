package creditnote

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	// CreateUnderInvoiceLockTxAudited serializes credit-note creation for one
	// invoice on the CALLER's tx (coordinator-owned, ADR-056): it takes a
	// per-invoice advisory lock, lists the invoice's existing credit notes,
	// lets `build` run the cap checks against that locked snapshot and return
	// the note to insert, and inserts the note AND its line items, so two
	// creates cannot both pass the caps and a header never commits without
	// its lines. The caller owns Begin/Commit/Rollback. emit writes the
	// create row on that tx (ADR-090).
	CreateUnderInvoiceLockTxAudited(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, lines []domain.CreditNoteLineItem, build func(tx *sql.Tx, existing []domain.CreditNote) (domain.CreditNote, error), emit func(tx *sql.Tx, created domain.CreditNote) error) (domain.CreditNote, error)
	// CreateUnderInvoiceLockDynamicTx: build returns the header AND lines —
	// for callers whose amounts derive from state read under locks taken
	// inside build (a note on a top-up takes the customer's credit lock).
	// The store numbers the note after build returns, then inserts it.
	CreateUnderInvoiceLockDynamicTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, numbers NumberGenerator, build func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error)) (domain.CreditNote, error)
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
	UpdateRefundStatus(ctx context.Context, tenantID, id string, status domain.RefundStatus, stripeRefundID string) error
	// UpdateRefundStatusAudited is UpdateRefundStatus with the ADR-090 in-tx
	// emission for the operator refund RETRY: `prior` is read under the row
	// lock in the write's own tx, and emit fires ONLY when the persisted refund
	// state actually moves — an idempotent retry that gets the same 'pending'
	// back from Stripe records nothing.
	UpdateRefundStatusAudited(ctx context.Context, tenantID, id string, w RefundStatusWrite, emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error) error
	// ApplyRefundWebhookStatus monotonically applies an async refund-webhook
	// status to the credit note carrying stripeRefundID: terminal
	// (succeeded/failed) always wins; a stale out-of-order 'pending' never
	// clobbers a terminal state. Returns ErrNotFound when no credit note carries
	// that refund id (foreign/dashboard refund, or the row hasn't committed yet).
	ApplyRefundWebhookStatus(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus) error
	// ApplyRefundWebhookStatusAudited runs the caller-supplied audit
	// emission on the same tx, ONLY when the monotonic guard actually
	// flipped a row (ADR-090) — stale redeliveries record nothing.
	ApplyRefundWebhookStatusAudited(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, emit func(tx *sql.Tx, cn domain.CreditNote) error) error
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
