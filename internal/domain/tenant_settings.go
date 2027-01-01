package domain

import (
	"fmt"
	"time"
)

// TenantSettings is one tenant's account settings, such as its currency,
// timezone, document numbering, tax setup and the company details its
// documents print.
type TenantSettings struct {
	TenantID        string `json:"tenant_id"`
	DefaultCurrency string `json:"default_currency"`
	Timezone        string `json:"timezone"`
	InvoicePrefix   string `json:"invoice_prefix"`
	// CreditNotePrefix starts every credit note number (CN-000001). Changing
	// it renames no issued note: the number is stored when the note is made.
	CreditNotePrefix string `json:"credit_note_prefix"`
	NetPaymentTerms  int    `json:"net_payment_terms"`
	// CreditBalanceLowThresholdCents is the level under which
	// credit.balance_low is sent (ADR-078). EventCreditBalanceLow says which
	// figure is compared with it. Nil sends none. The depleted and recovered
	// events do not depend on it.
	CreditBalanceLowThresholdCents *int64 `json:"credit_balance_low_threshold_cents,omitempty"`
	// TopupCreditValidDays is how many days credit bought with a top-up stays
	// usable after its payment. A new top-up copies it onto its line
	// (InvoiceLineItem.CreditValidDays), so a later change leaves an unpaid
	// one as it was. Nil: bought credit never expires.
	TopupCreditValidDays *int `json:"topup_credit_valid_days,omitempty"`
	// CustomerTopupMinCents is the smallest purchase of credit a customer can
	// start from their cost link, in minor units of the customer's currency.
	// Nil: customers cannot buy from the link.
	CustomerTopupMinCents *int64  `json:"customer_topup_min_cents,omitempty"`
	TaxRate               float64 `json:"tax_rate"` // Percent rate (4-decimal precision via NUMERIC(7,4)). 7.25 = 7.25%. ADR-042/043.
	TaxName               string  `json:"tax_name,omitempty"`
	TaxInclusive          bool    `json:"tax_inclusive"`
	// TaxProvider selects the backend that computes tax (internal/tax):
	// 'none' charges no tax, 'manual' applies the flat TaxRate above, and
	// 'stripe_tax' asks Stripe Tax.
	TaxProvider string `json:"tax_provider"`
	// DefaultProductTaxCode is the product tax code Stripe Tax uses for every
	// line. The first save sets txcd_10103001, software for business use. The
	// other tax providers ignore it.
	DefaultProductTaxCode string `json:"default_product_tax_code,omitempty"`
	CompanyName           string `json:"company_name,omitempty"`
	// The seller's address, as the invoice prints it.
	CompanyAddressLine1 string `json:"company_address_line1,omitempty"`
	CompanyAddressLine2 string `json:"company_address_line2,omitempty"`
	CompanyCity         string `json:"company_city,omitempty"`
	CompanyState        string `json:"company_state,omitempty"`
	CompanyPostalCode   string `json:"company_postal_code,omitempty"`
	// CompanyCountry (ISO-3166 alpha-2) is the country the business is
	// registered in.
	CompanyCountry string `json:"company_country,omitempty"`
	CompanyEmail   string `json:"company_email,omitempty"`
	CompanyPhone   string `json:"company_phone,omitempty"`
	// LogoURL is shown in emails and on the hosted invoice page. The PDFs
	// do not print it.
	LogoURL string `json:"logo_url,omitempty"`
	// BrandColor is a 7-character hex accent color (#rrggbb) for the company
	// name and a thin bar on invoice PDFs. Empty means no brand, and the PDF
	// uses its neutral default palette.
	BrandColor string `json:"brand_color,omitempty"`
	// TaxID is the seller's tax identifier (VAT, EIN, GSTIN, ABN, ...),
	// printed in the invoice "From" block. It is separate from customer.TaxID
	// and billing_profile.TaxID, which hold the buyer's identifier.
	TaxID string `json:"tax_id,omitempty"`
	// SupportURL is where customers get help with a bill: linked in emails
	// and on the hosted invoice page, and printed at the foot of invoice and
	// credit-note PDFs.
	SupportURL string `json:"support_url,omitempty"`
	// InvoiceFooter is printed under the totals on invoice PDFs and on the
	// hosted invoice page. Each invoice keeps the footer it was issued with
	// (copied into invoices.footer at issue, ADR-109), so an edit applies to
	// invoices issued after it. A draft shows the current text.
	InvoiceFooter string    `json:"invoice_footer,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Location returns the account's billing timezone: UTC when none is set, and
// an error, never UTC, for a name that does not load. Period boundaries are
// computed in it, so a guessed zone would move usage between months.
func (ts TenantSettings) Location() (*time.Location, error) {
	if ts.Timezone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(ts.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load tenant timezone %q: %w", ts.Timezone, err)
	}
	return loc, nil
}
