// Package tax works out the tax of an invoice. tenant_settings.tax_provider
// chooses how: NoneProvider (no tax), ManualProvider (one rate for everything)
// or StripeTaxProvider (Stripe Tax).
//
// Calculate works the tax out when an operator finalizes an invoice, and when
// a top-up is made. It records nothing outside Hardcount. If it fails, the
// request is refused.
//
// Commit records the tax at the provider once the invoice is issued. Reverse
// undoes it for a void or a credit note; a write-off reverses none (ADR-111).
// Only Stripe Tax has something to record. Both send a reference made from the
// invoice's or the credit note's ID, and Stripe refuses a second record with
// the same one.
package tax

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Provider works out tax in one way.
type Provider interface {
	// Name returns the provider's name, as in tenant_settings.tax_provider and
	// invoices.tax_provider.
	Name() string

	// Calculate works out the tax. It must record nothing outside Hardcount;
	// Commit does that.
	Calculate(ctx context.Context, req Request) (*Result, error)

	// Commit records the calculation calcRef at the provider as the tax of the
	// invoice. Save the transaction ID it returns: a later void or credit note
	// needs it to reverse the tax. none and manual do nothing and return an
	// empty result.
	Commit(ctx context.Context, calcRef, invoiceID string) (CommitResult, error)

	// Reverse undoes recorded tax, for a credit note or a void. none and
	// manual return an empty result.
	Reverse(ctx context.Context, req ReversalRequest) (*ReversalResult, error)
}

// CommitResult is what Commit recorded: the transaction's ID and its lines,
// for the invoice to keep. A credit note needs the lines to reverse the tax
// line by line. Lines is nil when they could not be read; the invoice's notes
// then reverse one amount for the whole.
type CommitResult struct {
	TransactionID string
	Lines         []domain.TaxTransactionLine
}

// ReversalMode says how much to reverse: full is the whole transaction,
// partial only the amount or the lines given.
type ReversalMode string

const (
	ReversalModeFull    ReversalMode = "full"
	ReversalModePartial ReversalMode = "partial"
)

// ReversalRequest is what to reverse.
type ReversalRequest struct {
	// OriginalTransactionID is the transaction Commit made. Required.
	OriginalTransactionID string

	// Reference names this reversal. Stripe allows each reference once in an
	// account, so the same one sent again does not reverse twice. Use the
	// credit note's ID, or "inv_taxrev_<id>" for a void. When it is empty,
	// CreditNoteID is used.
	Reference string

	// CreditNoteID is the credit note the reversal is for, if any.
	CreditNoteID string

	// InvoiceID is only for the log.
	InvoiceID string

	// Mode is full or partial. Full ignores GrossAmountCents.
	Mode ReversalMode

	// GrossAmountCents is the amount to reverse, tax included, as a positive
	// number. Only a partial reversal without Lines uses it.
	GrossAmountCents int64

	// Lines, when set, reverses line by line in place of GrossAmountCents
	// (ADR-143).
	Lines []ReversalLine
}

// ReversalLine is the amount and tax to reverse on one line of the
// transaction, as positive numbers. AmountCents is before tax, unless the
// line's price included tax: then it includes it, as at Stripe.
type ReversalLine struct {
	OriginalLineID string
	Reference      string
	AmountCents    int64
	TaxCents       int64
}

// ReversalResult is the transaction a reversal made. TransactionID is empty
// for a provider that records nothing.
type ReversalResult struct {
	TransactionID string
}

// CustomerTaxStatus is domain's, so that callers of a provider need no second
// import.
type CustomerTaxStatus = domain.CustomerTaxStatus

const (
	StatusStandard      = domain.TaxStatusStandard
	StatusExempt        = domain.TaxStatusExempt
	StatusReverseCharge = domain.TaxStatusReverseCharge
)

// Address is the customer's billing address, which decides the tax at Stripe.
type Address struct {
	Line1      string
	Line2      string
	City       string
	State      string
	PostalCode string
	Country    string // ISO-3166 alpha-2
}

// Request is an invoice to work out the tax of.
type Request struct {
	// Currency is the invoice's currency code. The provider puts it in the
	// form it needs.
	Currency string

	// From the customer's billing profile.
	CustomerAddress      Address
	CustomerTaxID        string
	CustomerTaxIDType    string
	CustomerStatus       CustomerTaxStatus
	CustomerExemptReason string // copied onto the invoice audit snapshot when Status == exempt

	// TaxInclusive is true when the line amounts include tax, which is then
	// taken out of them. Otherwise it is added on top.
	TaxInclusive bool

	// LineItems are all lines of the invoice, in one request: the provider
	// rounds the tax over the whole.
	LineItems []RequestLine

	// DefaultTaxCode is the product tax code for a line without one, such as
	// "txcd_10103001" (business SaaS).
	DefaultTaxCode string
}

// RequestLine is one line to tax.
type RequestLine struct {
	// Ref is the caller's name for the line, such as "line_0". Result.Lines
	// has the same one.
	Ref         string
	AmountCents int64
	Quantity    int64
	// TaxCode is the line's Stripe product tax code. When empty,
	// DefaultTaxCode is used.
	TaxCode string
}

// Result is the tax a provider worked out.
type Result struct {
	Provider string // "none" | "manual" | "stripe_tax"

	// CalculationID is the calculation at Stripe, for Commit. Empty when the
	// provider keeps none.
	CalculationID string

	// For the whole invoice.
	TotalTaxCents int64
	EffectiveRate float64 // Percent rate (4-decimal precision). 8.875 = 8.875%. ADR-042/043.

	// TaxName and TaxCountry are what the invoice's tax row shows. When
	// several taxes apply, such as state and local, Breakdowns has each.
	TaxName    string
	TaxCountry string

	// ReverseCharge is true when the buyer pays the tax themselves. The PDF
	// prints the notice for it.
	ReverseCharge bool

	// Exempt is true when the customer is exempt. ExemptReason is the reason
	// in their billing profile, for the invoice to keep.
	Exempt       bool
	ExemptReason string

	// Lines has one result for each line of the request, in the same order.
	Lines []ResultLine

	// Breakdowns are the single taxes. The PDF lists them when there is more
	// than one.
	Breakdowns []Breakdown

	// RequestRaw and ResponseRaw are what was sent and received, kept in
	// tax_calculations. NoneProvider leaves them empty.
	RequestRaw  []byte
	ResponseRaw []byte
}

// ResultLine is the tax of one line.
type ResultLine struct {
	Ref string
	// NetAmountCents is the line's amount before tax.
	NetAmountCents int64
	TaxAmountCents int64
	TaxRate        float64 // Percent rate (4-decimal precision). ADR-042/043.
	TaxName        string
	Jurisdiction   string // e.g. "US-CA", "IN-MH"
	TaxCode        string
	// TaxabilityReason is Stripe's reason for the line's tax, such as
	// "standard_rated", "reverse_charge" or "not_collecting". Empty from the
	// other providers. Stripe may add new ones, so the PDF and the dashboard
	// must accept a value they do not know.
	TaxabilityReason string
}

// Breakdown is one of the taxes that make up the total. Most invoices have
// one. Some places have several, such as state and local tax in the US, or
// CGST and SGST in India.
type Breakdown struct {
	Jurisdiction string
	Name         string
	Rate         float64 // Percent rate (4-decimal precision). ADR-042/043.
	AmountCents  int64
}

// exemptResult returns a zero-tax result for an exempt or reverse-charge
// customer. All providers use it, so the PDF prints the same notice for each.
// A line's net stays its full amount.
func exemptResult(providerName string, req Request, reverseCharge bool, exemptReason string) *Result {
	lines := make([]ResultLine, len(req.LineItems))
	for i, li := range req.LineItems {
		lines[i] = ResultLine{Ref: li.Ref, NetAmountCents: li.AmountCents}
	}
	return &Result{
		Provider:      providerName,
		Lines:         lines,
		ReverseCharge: reverseCharge,
		Exempt:        !reverseCharge,
		ExemptReason:  exemptReason,
	}
}
