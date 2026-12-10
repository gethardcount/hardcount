package domain

// TaxTransactionLine is one line of an invoice's tax transaction, as Stripe
// Tax recorded it. Hardcount stores the lines with the transaction id when it
// commits the invoice's tax. A credit note's tax is split over them, and its
// reversal names them (ADR-143).
type TaxTransactionLine struct {
	// ID is Stripe's id for the line (tax_li_…).
	ID string `json:"id"`
	// Ref is the reference Hardcount sent for the line: line_0, line_1, …
	Ref string `json:"ref"`
	// AmountCents is Stripe's amount: the net on a tax-exclusive line, the
	// gross on a tax-inclusive one.
	AmountCents int64 `json:"amount_cents"`
	TaxCents    int64 `json:"tax_cents"`
	Inclusive   bool  `json:"inclusive"`
}

// GrossCents is the line's amount with its tax.
func (l TaxTransactionLine) GrossCents() int64 {
	if l.Inclusive {
		return l.AmountCents
	}
	return l.AmountCents + l.TaxCents
}

// InvoiceTaxRecord is what an invoice holds of its Stripe Tax reporting: the
// provider that taxed it, the calculation, the committed transaction and that
// transaction's lines. Lines is nil when the transaction was committed before
// lines were stored, or not committed yet.
type InvoiceTaxRecord struct {
	Provider      string
	CalculationID string
	TransactionID string
	Lines         []TaxTransactionLine
}

// ReportedToStripeTax reports whether Stripe Tax calculated or recorded the
// invoice, so a credit note on it owes Stripe a reversal. It is the test the
// issue statement makes when it sets tax_reversal_pending
// (creditnote.PostgresStore.TransitionStatusTx).
func (r InvoiceTaxRecord) ReportedToStripeTax() bool {
	return r.Provider == "stripe_tax" && (r.CalculationID != "" || r.TransactionID != "")
}
