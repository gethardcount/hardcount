package domain

// TaxFacts is what one tax calculation produces. Whoever writes an invoice
// copies it whole from applyTax, so no field can be forgotten. A lost one
// would do harm: tax charged and never reported, or an invoice without its
// reverse-charge text. Add a new tax field here.
//
// domain.Invoice and others embed it without a tag, so its fields are
// top-level fields in the JSON.
//
// TaxTransactionID, TaxNextRetryAt and TaxInclusive are not here, because no
// calculation produces them.
type TaxFacts struct {
	TaxAmountCents int64   `json:"tax_amount_cents"`
	TaxRate        float64 `json:"tax_rate"` // Percent rate (4-decimal precision via NUMERIC(7,4)). 7.25 = 7.25%. ADR-042/043.
	TaxName        string  `json:"tax_name,omitempty"`
	TaxCountry     string  `json:"tax_country,omitempty"`
	TaxID          string  `json:"tax_id,omitempty"`
	// These fields keep the tax decision, because the provider deletes its
	// calculation (Stripe after 90 days). TaxCalculationID is what Commit
	// turns into a tax transaction at finalize.
	TaxProvider      string `json:"tax_provider,omitempty"`
	TaxCalculationID string `json:"tax_calculation_id,omitempty"`
	TaxReverseCharge bool   `json:"tax_reverse_charge,omitempty"`
	TaxExemptReason  string `json:"tax_exempt_reason,omitempty"`
}
