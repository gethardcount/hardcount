package domain

import (
	"time"
)

// CustomerTaxStatus drives the tax decision for a customer. It mirrors the
// CHECK constraint on customer_billing_profiles.tax_status.
type CustomerTaxStatus string

const (
	// TaxStatusStandard: a regular taxable customer. Tax is applied by the
	// provider's rules.
	TaxStatusStandard CustomerTaxStatus = "standard"
	// TaxStatusExempt: the customer is not taxable (a reseller, a non-profit,
	// a government entity with a certificate on file). Tax is zero, and
	// exempt_reason is recorded on the invoice for audit.
	TaxStatusExempt CustomerTaxStatus = "exempt"
	// TaxStatusReverseCharge: a B2B buyer accounts for the tax itself in its
	// own jurisdiction (EU VAT reverse charge, Indian GST RCM, and so on). Tax
	// is zero on the seller's invoice. The PDF prints the legally required
	// legend that tells the buyer to self-assess.
	TaxStatusReverseCharge CustomerTaxStatus = "reverse_charge"
)

// CustomerStatus says whether a customer is active or archived.
type CustomerStatus string

const (
	CustomerStatusActive   CustomerStatus = "active"
	CustomerStatusArchived CustomerStatus = "archived"
)

// Customer is one of a tenant's customers: the account Hardcount bills.
type Customer struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id,omitempty"`
	ExternalID  string `json:"external_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	// AdditionalEmails are copied in on emails about bills, such as an invoice
	// or a receipt (ADR-082). Never copy them in on an email with a
	// credential, such as a password reset. There are at most 10, in lower
	// case (NormalizeAdditionalEmails), and they are stored encrypted.
	AdditionalEmails []string       `json:"additional_emails,omitempty"`
	Status           CustomerStatus `json:"status"`
	// StopWhenCreditRunsOut is whether the gate (GET /v1/gate) refuses the
	// customer once their credit is used up. An operator turns it off for a
	// customer billed by invoice, who holds no credit and would be refused.
	StopWhenCreditRunsOut bool `json:"stop_when_credit_runs_out"`
	// PlanID is the plan of the customer's active subscription, nil when
	// they have none. It is read, never written: the customer create sets
	// the plan by making that subscription.
	PlanID *string `json:"plan_id"`
	// Never add the cost-dashboard token here with a json tag: every read of a
	// customer would show that credential.

	// StripeCustomerID is the customer at Stripe that stands for this one. It
	// is made when they first add a card
	// (paymentmethods.StripeAdapter.EnsureStripeCustomer), and empty until
	// then. Nothing else stores the link.
	StripeCustomerID string `json:"stripe_customer_id,omitempty"`
	// Livemode is the customer's mode. A lookup that starts without a tenant
	// fills it, such as GetByCostDashboardToken for the public cost page. The
	// caller must then put it on ctx with postgres.WithLivemode. Without that,
	// row-level security assumes live mode, and a test customer's reads find
	// nothing.
	Livemode  bool      `json:"livemode,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BillingProfileStatus says whether a customer's billing profile is
// incomplete or ready.
type BillingProfileStatus string

const (
	BillingProfileIncomplete BillingProfileStatus = "incomplete"
	BillingProfileReady      BillingProfileStatus = "ready"
)

// CustomerBillingProfile is a customer's billing details: legal name, phone,
// address, currency and tax settings.
type CustomerBillingProfile struct {
	CustomerID   string `json:"customer_id"`
	TenantID     string `json:"tenant_id,omitempty"`
	LegalName    string `json:"legal_name,omitempty"`
	Phone        string `json:"phone,omitempty"`
	AddressLine1 string `json:"address_line1,omitempty"`
	AddressLine2 string `json:"address_line2,omitempty"`
	City         string `json:"city,omitempty"`
	State        string `json:"state,omitempty"`
	PostalCode   string `json:"postal_code,omitempty"`
	Country      string `json:"country,omitempty"`
	Currency     string `json:"currency,omitempty"`
	// TaxStatus decides the customer's tax, whatever the provider. Both
	// 'exempt' and 'reverse_charge' make it zero. The PDF differs: one gives
	// the reason for the exemption, and the other tells the buyer to account
	// for the tax.
	TaxStatus       CustomerTaxStatus    `json:"tax_status"`
	TaxExemptReason string               `json:"tax_exempt_reason,omitempty"`
	TaxID           string               `json:"tax_id"`
	TaxIDType       string               `json:"tax_id_type"`
	ProfileStatus   BillingProfileStatus `json:"profile_status"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// PaymentSetupStatus is the state of a customer's payment setup.
type PaymentSetupStatus string

const (
	PaymentSetupMissing PaymentSetupStatus = "missing"
	PaymentSetupPending PaymentSetupStatus = "pending"
	PaymentSetupReady   PaymentSetupStatus = "ready"
)

// CustomerPaymentSetup is a customer's payment setup: its status, whether a
// default payment method is present, and that method's card details.
type CustomerPaymentSetup struct {
	CustomerID                  string             `json:"customer_id"`
	TenantID                    string             `json:"tenant_id,omitempty"`
	SetupStatus                 PaymentSetupStatus `json:"setup_status"`
	DefaultPaymentMethodPresent bool               `json:"default_payment_method_present"`
	PaymentMethodType           string             `json:"payment_method_type,omitempty"`
	StripeCustomerID            string             `json:"stripe_customer_id,omitempty"`
	StripePaymentMethodID       string             `json:"stripe_payment_method_id,omitempty"`
	CardBrand                   string             `json:"card_brand,omitempty"`
	CardLast4                   string             `json:"card_last4,omitempty"`
	CardExpMonth                int                `json:"card_exp_month,omitempty"`
	CardExpYear                 int                `json:"card_exp_year,omitempty"`
	LastVerifiedAt              *time.Time         `json:"last_verified_at,omitempty"`
	CreatedAt                   time.Time          `json:"created_at"`
	UpdatedAt                   time.Time          `json:"updated_at"`
}
