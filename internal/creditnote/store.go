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
// transaction, so use the value only on that transaction. The insert refuses
// an empty value, or one of another invoice, but it cannot tell another
// transaction.
type LockedNotes struct {
	invoiceID string
	notes     []domain.CreditNote
}

// mustBeFor refuses a value that LockNotesTx did not make, or made for another
// invoice than invoiceID.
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
	// InsertNoteTx numbers a note and inserts it with its lines. tx must be
	// the transaction on which LockNotesTx returned locked. An empty locked,
	// or one of another invoice, is refused.
	InsertNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, locked LockedNotes, numbers NumberGenerator, cn domain.CreditNote, lines []domain.CreditNoteLineItem) (domain.CreditNote, error)
	// ListPendingCreditNoteTaxReversal returns, for every tenant in one mode,
	// the issued notes that still owe Stripe a tax reversal and whose next try
	// has come. The invoice must already have a tax transaction to reverse.
	ListPendingCreditNoteTaxReversal(ctx context.Context, batch int, livemode bool) ([]domain.CreditNote, error)
	// InvoiceTaxRecordTx reads what Stripe Tax recorded for the invoice. A
	// note's tax is worked out from it (splitNote), so the caller holds the
	// invoice's credit-note lock.
	InvoiceTaxRecordTx(ctx context.Context, tx *sql.Tx, invoiceID string) (domain.InvoiceTaxRecord, error)
	// LockCreditNotesTx takes the invoice's credit-note lock on the caller's tx,
	// held to commit.
	LockCreditNotesTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) error
	// StripeRefundsWithNoNoteTx adds up the refunds made in Stripe of the
	// invoice's payment that no note holds and that moved, or may still move,
	// money. It leaves out exceptRefundID, the one being recorded ("" leaves
	// out none). The caller holds the invoice's credit-note lock.
	StripeRefundsWithNoNoteTx(ctx context.Context, tx *sql.Tx, invoiceID, exceptRefundID string) (int64, error)
	// ReturnRefundAnotherWayTx moves the amount of an issued note's failed
	// card refund to out_of_band. It returns false when the refund is no
	// longer failed, or is no longer refundCents.
	ReturnRefundAnotherWayTx(ctx context.Context, tx *sql.Tx, creditNoteID string, refundCents int64) (bool, error)
	// ClaimRefundForRetry moves an issued note's card refund to unknown and
	// saves key, the key of the request about to be sent. It returns false,
	// and writes nothing, when the status, the refund id or the counter is no
	// longer the one given.
	ClaimRefundForRetry(ctx context.Context, tenantID, creditNoteID, refundID string, status domain.RefundStatus, seq int64, key string) (bool, error)
	// BeginTx starts a transaction for one tenant. The service makes and
	// issues a note on it, with every other write the note needs, so they
	// commit together (ADR-056).
	BeginTx(ctx context.Context, tenantID string) (*sql.Tx, error)
	Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error)
	List(ctx context.Context, filter ListFilter) ([]domain.CreditNote, error)
	// IssuedNotesCents adds up every issued credit note on the invoice.
	IssuedNotesCents(ctx context.Context, tenantID, invoiceID string) (int64, error)
	// ListIssuedByInvoice returns every issued credit note on the invoice,
	// newest first and with no page limit, because the invoice's PDF prints
	// each one.
	ListIssuedByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
	// Count counts the credit notes the filter matches, ignoring its limit and
	// offset.
	Count(ctx context.Context, filter ListFilter) (int, error)
	// Stats counts the tenant's credit notes by status, and adds up the money
	// of the issued ones per currency.
	Stats(ctx context.Context, tenantID string) (Stats, error)
	// IssueDraftTx issues a draft note on the caller's transaction. issued is
	// false when the note is not a draft, so an audit row is written only for
	// an issue that happened. There is no method that sets a status without
	// that check. With reverseTax false the note owes no tax reversal: that is
	// a lost dispute's note.
	IssueDraftTx(ctx context.Context, tx *sql.Tx, tenantID, id string, reverseTax bool) (issued bool, err error)
	// UpdateRefundStatusAudited saves a note's refund status by the rules on
	// RefundStatusWrite. A non-nil emit runs in the same transaction, also
	// when the row stays as it was, so the caller decides what to audit
	// (ADR-090). emit gets:
	//   - the row after the write;
	//   - the refund status before it, read under the row's lock;
	//   - whether the row changed.
	UpdateRefundStatusAudited(ctx context.Context, tenantID, id string, w RefundStatusWrite, emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error) error
	// SetTaxTransaction saves the ID of the note's tax reversal at Stripe. The
	// note then owes none.
	SetTaxTransaction(ctx context.Context, tenantID, id string, taxTransactionID string) error
	// SetTaxReversalPending says whether the note owes a tax reversal. Issuing
	// and SetTaxTransaction set that themselves. This is for the retry job, to
	// clear it on a note that has nothing to reverse.
	SetTaxReversalPending(ctx context.Context, tenantID, id string, pending bool) error
	// RecordTaxReversalFailure saves the message of a failed reversal and the
	// time of the next try. It does nothing once the reversal is saved.
	RecordTaxReversalFailure(ctx context.Context, tenantID, id, message string, next time.Time) error
	ListLineItems(ctx context.Context, tenantID, creditNoteID string) ([]domain.CreditNoteLineItem, error)

	// The methods below serve refunds made in Stripe outside Hardcount
	// (ADR-134): their invoice_stripe_refunds rows, and the credit notes
	// that hold them.

	// InvoiceForStripeRefundTx returns the invoice a refund already belongs
	// to: the one its row names, else the one whose credit note holds it.
	// errs.ErrNotFound when neither exists.
	InvoiceForStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (string, error)
	// StripeRefundTx reads the refund's row; found is false when there is
	// none. It takes no lock, so lock the refund's invoice row first (the rule
	// at the top of service_stripe_refund.go).
	StripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (row domain.InvoiceStripeRefund, found bool, err error)
	// CreditNoteByStripeRefundTx returns the credit note holding the refund
	// id, if any.
	CreditNoteByStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (cn domain.CreditNote, found bool, err error)
	// ListByInvoiceTx lists every credit note on the invoice. A caller that
	// checks what the invoice has left to return holds its credit-note lock.
	ListByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error)
	InsertStripeRefundTx(ctx context.Context, tx *sql.Tx, tenantID string, row domain.InvoiceStripeRefund) (domain.InvoiceStripeRefund, error)
	// UpdateStripeRefundSnapshotTx saves a newer event's status, reason,
	// failure reason and event ID on the refund's row. It never changes the
	// outcome.
	UpdateStripeRefundSnapshotTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot) (domain.InvoiceStripeRefund, error)
	// DecideStripeRefundTx saves the outcome of a refund that was awaiting
	// one, with the event that decided it.
	DecideStripeRefundTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot, outcome domain.StripeRefundOutcome, reason domain.StripeRefundReviewReason, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// AttachStripeRefundTx makes a refund made in Stripe the card refund of an
	// issued note whose own refund failed. attached is false when the note's
	// refund ID or status has changed since the caller read it.
	AttachStripeRefundTx(ctx context.Context, tx *sql.Tx, creditNoteID, priorRefundID, stripeRefundID string, status domain.RefundStatus) (attached bool, err error)
	// LinkStripeRefundTx marks a needs_review or dismissed row as recorded by
	// the credit note.
	LinkStripeRefundTx(ctx context.Context, tx *sql.Tx, id, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// DismissStripeRefundTx marks a needs_review row as handled outside
	// Hardcount.
	DismissStripeRefundTx(ctx context.Context, tx *sql.Tx, id, note string, at time.Time) (domain.InvoiceStripeRefund, error)
	// ApplyRefundWebhookStatusTx moves the refund status of the note that
	// holds stripeRefundID, when an event may make that move
	// (domain.RefundMove). found is false when no note holds the ID; flipped
	// says whether the status moved.
	ApplyRefundWebhookStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus) (cn domain.CreditNote, flipped, found bool, err error)
	ListStripeRefundsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	ListStripeRefundsByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	// StripeRefundsNeedingReviewByInvoices returns, by invoice ID, how many
	// refunds made in Stripe are flagged needs_review, and the one a
	// refunded_in_stripe notice would show. An invoice's other notices can win
	// over it.
	StripeRefundsNeedingReviewByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error)
}

// Stats is the figures at the top of the Credit Notes page. They cover every
// note, not only those the page has loaded.
type Stats struct {
	IssuedCount int `json:"issued_count"`
	VoidedCount int `json:"voided_count"`
	// ByCurrency has one entry for each currency with an issued note, the
	// tenant's default currency first. Amounts in different currencies are
	// never added.
	ByCurrency []CurrencyStats `json:"by_currency"`
}

// CurrencyStats adds up the issued credit notes in one currency. A voided note
// moved no money, so it is left out.
type CurrencyStats struct {
	Currency   string `json:"currency"`
	TotalCents int64  `json:"total_cents"`
	// Each card refund counts in one of these three. RefundedCents has those
	// that succeeded and RefundFailedCents those that failed.
	// RefundPendingCents has all others, because nothing confirms them yet:
	// pending at Stripe, no clear answer, or a result that was never saved.
	RefundedCents      int64 `json:"refunded_cents"`
	RefundPendingCents int64 `json:"refund_pending_cents"`
	RefundFailedCents  int64 `json:"refund_failed_cents"`
	CreditedCents      int64 `json:"credited_cents"`
	OutOfBandCents     int64 `json:"out_of_band_cents"`
}

// RefundNeedsAttention is a value of the list's refund_status filter, not a
// refund status. It matches the notes whose refund the operator must look at.
const RefundNeedsAttention = "needs_attention"

type ListFilter struct {
	TenantID   string
	InvoiceID  string
	CustomerID string
	Status     string
	// RefundStatus keeps the notes with this refund status, or those of
	// domain.CreditNoteRefundNeedsAttentionSQL when it is
	// RefundNeedsAttention.
	RefundStatus string
	Limit        int
	Offset       int
	Sort         string // closed allow-list (validated in store); empty defaults to created_at
	SortDir      string // "asc" or "desc"; empty defaults to desc
}
