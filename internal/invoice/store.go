package invoice

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/walk"
)

// Store is what Service needs from the database. Other packages reach the
// methods they need through their own interfaces.
type Store interface {
	// CreateWithLineItems inserts an invoice and its lines in one transaction.
	// number runs first and returns the invoice number, so a create that fails
	// gives it back. afterInsert runs last, and writes what must commit with
	// the invoice, such as the audit row. An error from either rolls
	// everything back (ADR-090).
	CreateWithLineItems(ctx context.Context, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem, number func(tx *sql.Tx) (string, error), afterInsert func(tx *sql.Tx, inv domain.Invoice) error) (domain.Invoice, error)
	// LinkTaxCalculationTx links the tax calculation recordID to invoiceID.
	// The calculation was saved before the invoice existed. It fails when it
	// does not change exactly one calculation that had no invoice.
	LinkTaxCalculationTx(ctx context.Context, tx *sql.Tx, invoiceID, recordID string) error
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	List(ctx context.Context, filter ListFilter) ([]domain.Invoice, int, error)
	// Void voids the invoice in one transaction. check runs on the locked row
	// before the status changes, and effects after it. An error from either
	// rolls the void back. Either may be nil.
	Void(ctx context.Context, tenantID, id string, check, effects func(tx *sql.Tx, locked domain.Invoice) error) (domain.Invoice, error)
	// Finalize issues an operator's draft in one transaction, with the dates
	// and tax of in. onFinalized writes the audit row before the commit. Its
	// error rolls everything back.
	Finalize(ctx context.Context, tenantID, id string, in FinalizeInput, onFinalized func(tx *sql.Tx, inv domain.Invoice) error) (domain.Invoice, error)
	// MarkPaidOffline marks an invoice paid by a payment outside Stripe. It
	// sets paid_out_of_band and no PaymentIntent. check runs on the locked row
	// and can refuse. record writes the audit row when this call paid the
	// invoice, and its error rolls the payment back. Do not use it for a card
	// payment.
	MarkPaidOffline(ctx context.Context, tenantID, id string, paidAt time.Time, check func(tx *sql.Tx, locked domain.Invoice) error, record func(tx *sql.Tx, paid domain.Invoice) error) (domain.Invoice, error)
	// SettleZeroDue marks a finalized invoice with nothing due as paid and
	// returns it. The payment must be pending or failed. It refuses any other
	// invoice, and the error says why (zeroDueRefusal).
	SettleZeroDue(ctx context.Context, tenantID, id string, paidAt time.Time) (domain.Invoice, error)
	// ChargeHoldStateTx returns the live charge hold, or none when it is not
	// set or has ended (ADR-127). The caller holds the row lock in tx.
	ChargeHoldStateTx(ctx context.Context, tx *sql.Tx, id string) (domain.ChargeHoldState, error)
	// HostedPaymentUnsettledTx reports whether the invoice has a payment page
	// that may still take money, or a payment there that is not recorded yet,
	// however old (domain.HostedPaymentUnsettledSQL). The caller holds the row
	// lock in tx.
	HostedPaymentUnsettledTx(ctx context.Context, tx *sql.Tx, id string) (bool, error)
	// ListAbandonedCustomerTopups lists, across tenants in ctx's mode, the
	// unpaid top-ups that customers started at or before madeBy. It leaves out
	// one whose payment may be in progress: its result is unknown, it has a
	// charge hold, or a payment page that may take money. It pages by
	// (created_at, id) after after, for walk.Walk.
	ListAbandonedCustomerTopups(ctx context.Context, madeBy time.Time, after walk.Key, limit int) ([]domain.Invoice, error)
	// ChargeHoldState reads the hold without a lock. Use it only to explain a
	// refusal.
	ChargeHoldState(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error)
	// ChargesHeld reports which of the invoices have a live charge hold, for
	// the notices.
	ChargesHeld(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error)
	// PaymentsToRefund reports which of the invoices have a payment to refund
	// in Stripe (domain.PaymentToRefundSQL). The others are absent.
	PaymentsToRefund(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error)

	// ClaimManualCollect takes the invoice's charge hold for Collect payment,
	// and returns it. The automatic charge uses the same hold, so only one
	// charge runs on an invoice at a time (ADR-127). An empty ChargeHold means
	// it was refused: another hold is live, a payment page is open, or the
	// invoice can no longer be charged.
	//
	// ReleaseChargeHold releases the hold if it is still the one given.
	ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error)
	ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error

	ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)

	// ListPendingTaxCommit lists, across tenants in one mode, the issued
	// invoices that have a Stripe Tax calculation but no transaction ID, until
	// the calculation expires. It leaves out an invoice that waits for its
	// next try (DeferTaxWork).
	ListPendingTaxCommit(ctx context.Context, batch int, livemode bool) ([]domain.Invoice, error)
	// ListPendingTaxReversal lists, across tenants in one mode, the voided
	// invoices whose tax was recorded at Stripe Tax and is not marked as
	// reversed. It leaves out an invoice that waits for its next try
	// (DeferTaxWork).
	ListPendingTaxReversal(ctx context.Context, batch int, livemode bool) ([]domain.Invoice, error)
	// MarkTaxReversed records that the invoice's tax was reversed, or that
	// there was nothing to reverse.
	MarkTaxReversed(ctx context.Context, tenantID, id string) error
	// DeferTaxWork sets when to try a failed tax commit or reversal again. The
	// two lists leave the invoice out until then. It writes nothing when
	// neither is still to do.
	DeferTaxWork(ctx context.Context, tenantID, id string, next time.Time) error

	// SetPublicToken replaces the token of the invoice's hosted page. It
	// returns errs.ErrNotFound for a missing invoice, and for a draft that is
	// not a top-up, because such a draft has no page.
	SetPublicToken(ctx context.Context, tenantID, invoiceID, token string) error

	// GetByPublicToken returns the invoice of a hosted page's token, and its
	// mode. The caller has no tenant or mode yet, because the page is public.
	// It must set this mode on ctx for every later read
	// (postgres.WithLivemode). It returns errs.ErrNotFound for an unknown or
	// empty token.
	GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error)

	// ListChargeAttemptsByInvoice returns the invoice's charge attempts, the
	// oldest first (ADR-102).
	ListChargeAttemptsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceChargeAttempt, error)
}

// OutstandingBalance is what a customer owes on issued invoices that are not
// paid, voided or written off. UnpaidCount is how many they are.
//
// To show an amount use ByCurrency: one per currency, the largest first.
// TotalCents adds all currencies together, so it means something only when
// there is one. It is kept for existing API callers.
type OutstandingBalance struct {
	TotalCents  int64            `json:"total_cents"`
	UnpaidCount int              `json:"unpaid_count"`
	ByCurrency  []CurrencyAmount `json:"by_currency"`
	// CreditApplied is true when credit paid a part of one of these invoices,
	// so its amount due is below its total.
	CreditApplied bool `json:"credit_applied"`
}

// CurrencyAmount is an amount in one currency's minor units.
type CurrencyAmount struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// The invoice list's attention values.
const (
	// AttentionDisputeOpen: a top-up with an open dispute on its own payment,
	// an appeal included.
	AttentionDisputeOpen = "dispute_open"
	// AttentionOutsideReturnUnrecorded: a paid top-up with a flagged refund
	// made in Stripe, which no credit note records.
	AttentionOutsideReturnUnrecorded = "outside_return_unrecorded"
	// AttentionPaymentToRefund: an invoice with a second payment, or one that
	// came after it was voided, not refunded in Stripe yet
	// (domain.PaymentToRefundSQL).
	AttentionPaymentToRefund = "payment_to_refund"
)

type ListFilter struct {
	TenantID       string
	CustomerID     string
	SubscriptionID string
	Status         string
	PaymentStatus  string
	// Search matches a part of the invoice number, in any case, or an invoice
	// of a customer in SearchCustomerIDs. Empty for no filter.
	Search string
	// SearchCustomerIDs are the customers whose name or email contains Search.
	// Service.List fills it in.
	SearchCustomerIDs []string
	// CreatedFrom and CreatedTo limit created_at, both ends included
	// (api/timefilter). A zero value sets no limit.
	CreatedFrom time.Time
	CreatedTo   time.Time
	// Overdue keeps the finalized invoices past their due date that are not
	// paid and whose payment result is not unknown.
	Overdue bool
	// IDs keeps only these invoices. Empty for no filter.
	IDs    []string
	Limit  int
	Offset int
	// Attention keeps the invoices that need one kind of action (the constants
	// above). Empty for no filter.
	Attention string
	// Sort is one of invoiceSort's keys. Empty for created_at.
	Sort string
	// SortDir is "asc" or "desc". Empty for desc.
	SortDir string
}
