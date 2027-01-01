package domain

import "time"

// CreditEntryType is the kind of a credit ledger entry: a grant, a usage, an
// expiry or an adjustment.
type CreditEntryType string

const (
	CreditGrant      CreditEntryType = "grant"
	CreditUsage      CreditEntryType = "usage"
	CreditExpiry     CreditEntryType = "expiry"
	CreditAdjustment CreditEntryType = "adjustment"
)

// MaxCreditGrantCents is the most credit one grant, one positive adjustment or
// one top-up may add (ADR-078): 1,000,000.00 in the credit's currency. It
// stops a mistyped amount.
const MaxCreditGrantCents = 100_000_000

// CreditLedgerEntry is one row of a customer's credit ledger.
type CreditLedgerEntry struct {
	ID         string          `json:"id"`
	TenantID   string          `json:"tenant_id,omitempty"`
	CustomerID string          `json:"customer_id"`
	EntryType  CreditEntryType `json:"entry_type"`
	// Currency is the row's own ISO-4217 code, uppercase (ADR-129). A credit
	// pays only invoices in its currency.
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
	// BalanceAfter is the customer's balance in this row's currency after
	// the row.
	BalanceAfter int64          `json:"balance_after"`
	Description  string         `json:"description"`
	InvoiceID    string         `json:"invoice_id,omitempty"`
	ExpiresAt    *time.Time     `json:"expires_at,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	// ConsumedCents is how much of a grant has been used, taken back or
	// written off as expired. amount_cents less this is what is left. Grants
	// are used oldest first. It means something only on rows that add credit,
	// and is 0 on the others.
	//
	// An expired grant's is set to its full amount, in the transaction that
	// writes the expiry (ADR-071). So an invoice dated earlier can never use
	// it again.
	//
	// On a row that returns a void's credit (ADR-132), it is the part that
	// went back to the grants it came from. That part is spent from those
	// grants and not from this row. The row's metadata names them
	// (restored_blocks).
	ConsumedCents int64 `json:"consumed_cents,omitempty"`

	// SourceCreditNoteID is the credit note that gave this credit. Only older
	// releases wrote it. A unique index allows one grant for each credit note.
	SourceCreditNoteID string `json:"source_credit_note_id,omitempty"`

	// SourceInvoiceReversalID is the voided invoice whose credit this row
	// gives back. A unique index allows one for each invoice. A second void of
	// the same invoice fails on it with ErrAlreadyExists
	// (credit.ReverseForInvoiceTx), and the customer is not credited twice.
	SourceInvoiceReversalID string `json:"source_invoice_reversal_id,omitempty"`

	// GrantKind says what the credit cost the customer (ADR-078): 'commit' was
	// bought with a top-up, and 'promotional' was free. Free credit is used
	// first. Empty means neither was said, as for goodwill, and is used
	// together with bought credit. Only the order of use and the reports read
	// it; the balance does not.
	GrantKind GrantKind `json:"grant_kind,omitempty"`

	// SourceInvoiceID is the top-up that paid for this grant (ADR-078).
	// InvoiceID is another thing: the invoice that used the credit, which many
	// rows can share.
	//
	// A unique index allows one grant for each top-up. Paying the top-up
	// checks that first, so an error from the index means a bug. Do not catch
	// it: after an error Postgres refuses everything else in the transaction.
	SourceInvoiceID string `json:"source_invoice_id,omitempty"`
}

// GrantKind says what a grant cost the customer (ADR-078).
type GrantKind string

const (
	// GrantKindCommit is credit bought with a top-up, whose ID is in
	// source_invoice_id.
	GrantKindCommit GrantKind = "commit"
	// GrantKindPromotional is free credit. It is used before all other.
	GrantKindPromotional GrantKind = "promotional"
)

// CreditReturn says what a void gave back of the credit its invoice had used
// (ADR-132). It goes back to the grants it came from, with their expiry and
// kind.
type CreditReturn struct {
	// ReturnedCents is the amount given back.
	ReturnedCents int64
	// ExpiredOnReturnCents is the part of it that expired at once, because its
	// grant had expired already.
	ExpiredOnReturnCents int64
}

// CreditBalance holds a customer's settled credit totals in one currency.
type CreditBalance struct {
	CustomerID string `json:"customer_id"`
	// Currency is the stored currency of the ledger rows this balance sums
	// (ADR-129). A customer with credit in two currencies has two balances.
	// They are never added together or converted.
	Currency     string `json:"currency"`
	BalanceCents int64  `json:"balance_cents"`
	TotalGranted int64  `json:"total_granted"`
	TotalUsed    int64  `json:"total_used"`
	TotalExpired int64  `json:"total_expired"`
	// TotalRevoked is bought credit taken back by a credit note on its top-up,
	// and TotalDeducted is credit an operator took off by hand. Together with
	// the others they account for every cent granted: TotalGranted = TotalUsed
	// + TotalExpired + TotalRevoked + TotalDeducted + BalanceCents.
	TotalRevoked  int64 `json:"total_revoked"`
	TotalDeducted int64 `json:"total_deducted"`
}

// CreditLiveBalance is a customer's credit at this moment, with one entry for
// each currency (ADR-129). billing.Engine.LiveCreditBalance works it out on
// each read; it is not stored.
type CreditLiveBalance struct {
	CustomerID string               `json:"customer_id"`
	Balances   []CreditLiveCurrency `json:"balances"`
	ComputedAt time.Time            `json:"computed_at"`
}

// CreditLiveCurrency is the customer's credit at this moment in one currency:
//
//   - BalanceCents is the credit that can be used now, without grants that
//     have expired and are not written off yet.
//   - WaitingForCreditCents is what their usage invoices are still to take
//     from it.
//   - UnbilledUsageCents is the usage that no invoice has billed yet.
//
// The balance less the other two is what is left: EstimatedRemainingCents when
// it is above zero, and PastZeroCents, as a positive number, when it is below.
// The other one is 0. So
//
//	EstimatedRemainingCents - PastZeroCents =
//	    BalanceCents - WaitingForCreditCents - UnbilledUsageCents
//
// All parts are returned, so the sum on a page adds up.
type CreditLiveCurrency struct {
	Currency                string `json:"currency"`
	BalanceCents            int64  `json:"balance_cents"`
	WaitingForCreditCents   int64  `json:"waiting_for_credit_cents"`
	UnbilledUsageCents      int64  `json:"unbilled_usage_cents"`
	EstimatedRemainingCents int64  `json:"estimated_remaining_cents"`
	PastZeroCents           int64  `json:"past_zero_cents"`
}

// SpendableCredit is a customer's credit in one currency. BalanceCents is what
// can be used now, without grants that have expired and are not written off
// yet. WaitingForCreditCents is what their usage invoices are still to take
// from it.
type SpendableCredit struct {
	BalanceCents          int64
	WaitingForCreditCents int64
}
