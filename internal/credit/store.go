package credit

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	AppendEntry(ctx context.Context, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, error)
	// AppendEntryAudited is AppendEntry that also runs emit in the same
	// transaction, so the ledger entry and its audit row are saved together or
	// not at all (ADR-090). emit gets the saved entry, with its id. A nil emit
	// writes no audit row.
	AppendEntryAudited(ctx context.Context, tenantID string, entry domain.CreditLedgerEntry, emit func(tx *sql.Tx, out domain.CreditLedgerEntry) error) (domain.CreditLedgerEntry, error)
	// AdjustAtomicAudited adds credit by hand, or deducts it when amountCents
	// is negative. A deduction is refused (errs.Invalid on amount_cents) when
	// it is more than the credit in that currency that has not expired. Two
	// deductions at once cannot overdraw the balance. emit is as in
	// AppendEntryAudited.
	AdjustAtomicAudited(ctx context.Context, tenantID, customerID, currency, description string, amountCents int64, emit func(tx *sql.Tx, out domain.CreditLedgerEntry) error) (domain.CreditLedgerEntry, error)
	// ListGrantSummaries returns the customer's credit blocks, newest first,
	// with what is left on each. A grant that expired and is not written off
	// yet still counts as left. includeExhausted adds the blocks with nothing
	// left.
	ListGrantSummaries(ctx context.Context, tenantID, customerID string, includeExhausted bool) ([]GrantSummary, error)
	// AppendEntryTx is AppendEntry on the caller's tx, for an entry that must
	// be saved with the caller's other writes, such as a top-up's grant with
	// its payment.
	AppendEntryTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, error)
	// LockCustomerCreditTx takes the customer's credit lock on tx, until tx
	// ends. Every writer of the ledger takes it before it reads. Taking it
	// again in the same tx is free.
	LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error
	// ApplyToInvoiceAtomic pays a usage invoice from the customer's credit and
	// returns the cents used. The ledger entry and the lower amount due are
	// saved together.
	//
	// It returns 0 when the customer has no credit, nothing is due or the
	// invoice is not finalized. An invoice that is not a usage invoice is
	// refused (errs.ErrInvalidState).
	//
	// at is the invoice's new updated_at, and zero means clock.Now(ctx). The
	// ledger entry is dated when it is written, not at `at`.
	ApplyToInvoiceAtomic(ctx context.Context, tenantID, customerID, invoiceID, invoiceDesc string, invoiceAmountCents int64, at time.Time) (int64, error)
	// GetBalance returns one balance per currency the customer's ledger
	// holds, ordered by currency; none for an empty ledger (ADR-129).
	GetBalance(ctx context.Context, tenantID, customerID string) ([]domain.CreditBalance, error)
	// GetSpendableCredit is, per currency, the credit a draw at `at` could use
	// and what the customer's invoices still have to draw from it.
	GetSpendableCredit(ctx context.Context, tenantID, customerID string, at time.Time) (map[string]domain.SpendableCredit, error)
	// GetSpendableBalanceTx is the credit a draw at `at` could use, per
	// currency, read on the caller's tx: the balance less what is left of
	// grants that expired before `at`. A currency the ledger does not hold is
	// absent.
	GetSpendableBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string, at time.Time) (map[string]int64, error)
	// ListBalances returns one page of the (customer, currency) balances the
	// filter picks ("" for all) and how many there are.
	ListBalances(ctx context.Context, tenantID string, filter domain.CreditBalanceFilter, limit, offset int) ([]domain.CreditBalance, int, error)
	ListEntries(ctx context.Context, filter ListFilter) ([]domain.CreditLedgerEntry, error)
	// CountEntries counts the entries that match the filter, ignoring its
	// limit, offset and sort, so a caller can tell that a page is not the
	// whole list.
	CountEntries(ctx context.Context, filter ListFilter) (int, error)
	// InvoiceCreditsTx adds up, per currency, the credit the invoice used and
	// the credit that credit notes on it gave back. Credit notes no longer
	// give credit back, but entries from older releases do (return.go). A void
	// gives back the difference.
	InvoiceCreditsTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID string) ([]InvoiceCredits, error)
	// ReturnCreditTx gives back credit an invoice used, on the caller's tx
	// (ADR-132). The credit goes back to the blocks it was drawn from, last
	// drawn first, and keeps their expiry and kind. What goes back to an
	// expired grant expires at once, by the expiry sweep's rule
	// (classifyRestore). The ledger gets one grant entry for the whole amount,
	// with the voided invoice as its source.
	ReturnCreditTx(ctx context.Context, tx *sql.Tx, tenantID string, in ReturnEntry) (domain.CreditLedgerEntry, domain.CreditReturn, error)

	// ExpireGrantAtomic writes off what is left of one expired grant and
	// returns the cents. It returns 0 and no error when nothing is left, which
	// is normal: the grant may have been used or expired since the caller
	// listed it.
	ExpireGrantAtomic(ctx context.Context, tenantID, customerID, grantID string) (int64, error)
	// ListExpiredGrants lists, for every tenant in ctx's mode, the grants past
	// their expires_at by the database's clock that still have credit. It
	// leaves out a grant that an invoice may still draw on
	// (domain.CreditDrawOwedSQL, ADR-071 §2).
	ListExpiredGrants(ctx context.Context) ([]domain.CreditLedgerEntry, error)

	// LockCommitGrantTx takes the customer's credit lock and returns the grant
	// that the top-up invoiceID paid for, so its figures stay as read until tx
	// ends. Live and PendingDrawInvoice are as of `at`. found is false when
	// the invoice paid for no grant.
	LockCommitGrantTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, bool, error)
	// RevokeForTopupNoteTx takes credit back from the grant a top-up paid for,
	// for a credit note on that top-up (ADR-080). It takes the customer's
	// credit lock. It fails when the grant is missing, and with
	// ErrCommitInsufficientRemaining when the grant has less left than the
	// note takes back.
	RevokeForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, revocation domain.TopupRevocation) error
	// ReadTopupGrantAndBalanceTx reads what LockCommitGrantTx reads, and the
	// customer's spendable balance in the grant's currency. It takes no lock,
	// so use it only to show figures, never to change them.
	ReadTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, int64, bool, error)
}

type ListFilter struct {
	TenantID   string
	CustomerID string
	EntryType  string
	InvoiceID  string
	Limit      int
	Offset     int
	Sort       string // closed allow-list (validated in store); empty defaults to created_at
	SortDir    string // "asc" or "desc"; empty defaults to desc
}

// InvoiceCredits is one currency's credit rows on one invoice.
type InvoiceCredits struct {
	Currency string
	// UsedCents is what the invoice's usage rows drew, as a positive amount.
	UsedCents int64
	// ReturnedCents is what credit notes on the invoice handed back.
	ReturnedCents int64
}
