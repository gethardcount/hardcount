package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/errs"
)

// InvoiceStatus is where an invoice is in its life: draft, finalized, paid,
// voided or uncollectible.
type InvoiceStatus string

const (
	InvoiceDraft     InvoiceStatus = "draft"
	InvoiceFinalized InvoiceStatus = "finalized"
	InvoicePaid      InvoiceStatus = "paid"
	InvoiceVoided    InvoiceStatus = "voided"
	// InvoiceUncollectible is an invoice the operator has given up on. It
	// still counts in the reports, unlike a voided one. Nothing sets it now.
	// Invoices written off on v0.12.0 or earlier have it, and can still be
	// voided or paid.
	InvoiceUncollectible InvoiceStatus = "uncollectible"
)

// InvoiceBillingReason says what made an invoice. It is empty on some older
// rows, which count as an operator's (OperatorComposed).
//
// SubscriptionCycle bills a period that ended. Manual is one an operator
// wrote. Topup is a draft that sells credit, and is issued when it is paid.
type InvoiceBillingReason string

const (
	BillingReasonSubscriptionCycle InvoiceBillingReason = "subscription_cycle"
	// BillingReasonSubscriptionCreate is a plan's base fee billed in advance.
	// Only older releases made one.
	BillingReasonSubscriptionCreate InvoiceBillingReason = "subscription_create"
	// BillingReasonSubscriptionCancel is the last invoice of a plan that ended
	// or changed in mid-period. It bills the usage from the period's start to
	// canceled_at.
	BillingReasonSubscriptionCancel InvoiceBillingReason = "subscription_cancel"
	// BillingReasonSubscriptionUpdate is an invoice for a change in
	// mid-period. Only older releases made one. It is not the period's own
	// invoice, of which there can be one.
	BillingReasonSubscriptionUpdate InvoiceBillingReason = "subscription_update"
	BillingReasonManual             InvoiceBillingReason = "manual"
	// BillingReasonThreshold is an invoice made in mid-period when a
	// subscription reached its spending limit. Only older releases made one.
	BillingReasonThreshold InvoiceBillingReason = "threshold"
	BillingReasonTopup     InvoiceBillingReason = "topup"
)

// InvoicePaymentStatus is the state of collecting an invoice's payment.
type InvoicePaymentStatus string

const (
	PaymentPending   InvoicePaymentStatus = "pending"
	PaymentSucceeded InvoicePaymentStatus = "succeeded"
	PaymentFailed    InvoicePaymentStatus = "failed"
	// PaymentUnknown: a charge was sent and its result is not known. Stripe is
	// still working on it, or its answer was lost. Every charge sets this
	// before its confirm. The webhook records the result, or the reconciler
	// asks Stripe a little later.
	PaymentUnknown InvoicePaymentStatus = "unknown"
)

// IsInFlight reports whether the result of a charge is not known yet. Whoever
// changes such an invoice must refuse or wait: a credit or a second charge
// could leave money that was taken unaccounted for. PaymentBlocksAction lists
// the exceptions.
//
// Code outside this file calls Invoice.PaymentInFlight instead; a test in
// internal/arch checks that.
func (s InvoicePaymentStatus) IsInFlight() bool {
	return s == PaymentUnknown
}

// PaymentInFlight reports whether a payment of this invoice may still take
// money, because its result is not known. Every action that must wait for that
// asks here.
//
// It does not look at the charge hold, which a charge takes before its payment
// exists. PaymentBlocksActionHeld does, for a void and an offline payment.
func (i Invoice) PaymentInFlight() bool {
	return i.PaymentStatus.IsInFlight()
}

// OperatorComposed reports whether an operator wrote the invoice (POST
// /v1/invoices). An empty reason counts as well: it is an older one. The tax
// of an operator's draft is worked out at finalize, and its lines keep the
// amounts that were entered.
func (i Invoice) OperatorComposed() bool {
	return i.BillingReason == "" || i.BillingReason == BillingReasonManual
}

// PaidFromCreditOnly reports whether this is a usage invoice. Only credit pays
// one, and credit pays nothing else (ADR-088). No card is charged for it and
// no payment is recorded, because the tax was paid when the credit was bought
// (ADR-078). What the credit does not cover waits for the customer's next
// purchase of credit, or for a void.
//
// Everything that applies credit, charges a card or records a payment asks
// this.
func (i Invoice) PaidFromCreditOnly() bool {
	return !i.OperatorComposed() && i.BillingReason != BillingReasonTopup
}

// AwaitingCredit reports whether a usage invoice has an amount that credit
// does not cover yet. The customer's next purchase of credit pays it first.
// The payment page, the PDF and the dashboard say so, and show no due date.
func (i Invoice) AwaitingCredit() bool {
	return i.PaidFromCreditOnly() && i.OpenForPayment() && i.AmountDueCents > 0
}

// PaidFromCreditOnlySQL is PaidFromCreditOnly as a SQL condition on the
// invoice row aliased i, for queries that count what credit still has to pay.
func PaidFromCreditOnlySQL(i string) string {
	return `COALESCE(` + i + `.billing_reason, '') NOT IN ('', '` + string(BillingReasonManual) + `', '` + string(BillingReasonTopup) + `')`
}

// PaidFromCreditCode names a usage invoice that credit does not cover yet. It
// is Collect payment's 409 code, the hosted page's pay_unavailable_reason and
// the invoice's attention reason.
const PaidFromCreditCode = "paid_from_credit"

// InvoiceAlreadyPaidCode is the error code when an invoice is paid already.
// Collect payment answers it with a 409, and the billing run takes it to mean
// that something else paid the invoice first.
const InvoiceAlreadyPaidCode = "invoice_already_paid"

// ErrCreditNotApplied means the customer's credit could not be applied and
// nothing was saved. The billing run leaves the invoice for the next one. Any
// later failure counts as an error of the run.
var ErrCreditNotApplied = errors.New("the customer's credit could not be applied")

// UnpaidTopup reports whether the invoice is a top-up not yet paid: a draft
// with no number that a payment issues and pays in one transaction. It is the
// one draft a payment can be taken for (OpenForPayment).
func (i Invoice) UnpaidTopup() bool {
	return i.Status == InvoiceDraft && i.BillingReason == BillingReasonTopup
}

// VoidedBeforeIssue reports whether the invoice was voided as a draft: it has
// no BillToSnapshot, which only issuing writes. Do not look at IssuedAt: an
// operator's draft has one. The PDF then says "Never issued". An invoice
// issued before migration 0177 and voided later has no BillToSnapshot either,
// and looks the same.
func (i Invoice) VoidedBeforeIssue() bool {
	return i.Status == InvoiceVoided && i.BillToSnapshot == nil
}

// OpenForPayment reports whether a payment may be taken for the invoice:
// a finalized one, or an unpaid top-up, whose tax was worked out before it
// was stored (Service.createTopup).
func (i Invoice) OpenForPayment() bool {
	return i.Status == InvoiceFinalized || i.UnpaidTopup()
}

// OpenForPaymentSQL is OpenForPayment as a predicate on the invoices table
// under alias, for the charge claims and their re-checks.
func OpenForPaymentSQL(alias string) string {
	return "(" + alias + ".status = 'finalized' OR (" + alias + ".status = 'draft' AND " + alias + ".billing_reason = 'topup'))"
}

// HasPaymentToReturn reports whether the invoice's payment anomaly is money
// the customer should get back: a second payment, or one on a voided invoice.
// Whether they have it back already is PaymentToRefundSQL's question.
func (i Invoice) HasPaymentToReturn() bool {
	return i.PaymentAnomalyKind == EventPaymentDuplicateCharge || i.PaymentAnomalyKind == EventPaymentReceivedOnVoidedInvoice
}

// PaymentToRefundSQL is true for an invoice aliased alias with a payment that
// the operator still has to refund in Stripe: HasPaymentToReturn, and its
// refunds that succeeded add up to less than it took. If a refund fails later,
// the invoice is back.
//
// A payment the bank took back in a lost dispute does not count, because
// Stripe refuses to refund it. When the amount is 0, which means not known,
// any refund counts as all of it.
//
// The invoice's notice, the list's payment_to_refund filter and the
// dashboard's Home page all use this.
func PaymentToRefundSQL(alias string) string {
	return "(" + alias + ".payment_anomaly_kind IN ('" + EventPaymentDuplicateCharge + "', '" + EventPaymentReceivedOnVoidedInvoice + "')" + `
		AND COALESCE((SELECT sum(r.amount_cents) FROM invoice_stripe_refunds r
			WHERE r.invoice_id = ` + alias + `.id AND r.stripe_payment_intent_id = ` + alias + `.payment_anomaly_payment_intent_id
			  AND r.outcome = '` + string(StripeRefundOtherPayment) + `' AND r.status = '` + string(StripeRefundSucceeded) + `'), 0)
			< GREATEST(` + alias + `.payment_anomaly_captured_cents, 1)
		AND NOT EXISTS (SELECT 1 FROM invoice_disputes d
			WHERE d.invoice_id = ` + alias + `.id AND d.stripe_payment_intent_id = ` + alias + `.payment_anomaly_payment_intent_id
			  AND d.status = '` + string(DisputeLost) + `'))`
}

// TopupPayWindow is how long after it was made an unpaid top-up can be paid.
// Its tax is fixed when it is made, from a calculation Stripe keeps 90 days;
// the 30 days left let a payment that started on the last day settle and
// report its tax.
const TopupPayWindow = 60 * 24 * time.Hour

// TopupTooOldCode is the refusal of a payment on an unpaid top-up past
// TopupPayWindow.
const TopupTooOldCode = "topup_too_old"

// ErrTopupTooOld refuses a payment the operator starts or records on an
// unpaid top-up past TopupPayWindow, and an email of its payment link.
var ErrTopupTooOld = errs.InvalidState(fmt.Sprintf(
	"This top-up is more than %d days old, so it can't be paid. Withdraw it and sell the credit again.",
	int(TopupPayWindow.Hours()/24))).WithCode(TopupTooOldCode)

// TopupTooOld reports an unpaid top-up made TopupPayWindow or more before
// now: no payment starts on it, and none is recorded. It is not part of
// OpenForPayment, so a payment that started earlier still settles, and the
// reconcilers still finish it.
func (i Invoice) TopupTooOld(now time.Time) bool {
	return i.UnpaidTopup() && !now.Before(i.CreatedAt.Add(TopupPayWindow))
}

// TopupPayableSQL is the negation of TopupTooOld as a predicate on the
// invoices table under alias, at the instant in the placeholder param, for
// the claims that start a payment.
func TopupPayableSQL(alias, param string) string {
	return fmt.Sprintf("NOT (%[1]s.status = 'draft' AND %[1]s.billing_reason = 'topup' AND %[1]s.created_at + make_interval(secs => %[3]d) <= %[2]s)",
		alias, param, int64(TopupPayWindow/time.Second))
}

// HasCardPayment reports whether the invoice was paid through Stripe, so money
// can go back to a card. It is false when it was paid by credit or outside
// Stripe, or owed nothing.
func (i Invoice) HasCardPayment() bool {
	return i.StripePaymentIntentID != ""
}

// IsPaidTopup reports a top-up its payment has issued: it granted its credit
// in that payment's transaction, and stays paid (a paid invoice is never
// voided).
func (i Invoice) IsPaidTopup() bool {
	return i.BillingReason == BillingReasonTopup && i.Status == InvoicePaid
}

// PaidAndSucceeded reports whether the invoice is paid and its payment status
// is succeeded: the paid test of the paths that record money given back
// (an unused credit refund, a refund made in Stripe and the operator's create).
func (i Invoice) PaidAndSucceeded() bool {
	return i.Status == InvoicePaid && i.PaymentStatus == PaymentSucceeded
}

// CardRefundsSQL returns what has gone back to the card that paid an invoice,
// or still may, as two columns for the invoice aliased inv:
//
//   - notes_cents: the card refunds of its credit notes, except voided ones.
//     Failed ones count, because they may be tried again. A refund made in
//     Stripe that a note has counts here, once;
//   - stripe_cents: the refunds made in Stripe that no note has, and that
//     moved money or may. What the operator decided about them does not
//     matter.
//
// except is a placeholder for one Stripe refund to leave out, which the caller
// is recording, or NULL.
func CardRefundsSQL(inv, except string) string {
	return `(SELECT COALESCE(SUM(cn.refund_amount_cents), 0) FROM credit_notes cn
		WHERE cn.tenant_id = ` + inv + `.tenant_id AND cn.invoice_id = ` + inv + `.id AND cn.status IN ('draft', 'issued')) AS notes_cents,
	(SELECT COALESCE(SUM(sr.amount_cents), 0) FROM invoice_stripe_refunds sr
		WHERE sr.tenant_id = ` + inv + `.tenant_id AND sr.invoice_id = ` + inv + `.id
		  AND sr.stripe_payment_intent_id = ` + inv + `.stripe_payment_intent_id
		  AND sr.status IN ('succeeded', 'pending', 'requires_action') AND sr.credit_note_id IS NULL
		  AND sr.stripe_refund_id IS DISTINCT FROM ` + except + `
		  AND NOT EXISTS (SELECT 1 FROM credit_notes h WHERE h.tenant_id = sr.tenant_id AND h.stripe_refund_id = sr.stripe_refund_id)) AS stripe_cents`
}

// Stripe's statuses of a payment, as Stripe sends them. The reconciler decides
// by them whether a charge was paid, failed or is still open.
// Invoice.ProviderPaymentStatus stores one.
const (
	ProviderPIRequiresPaymentMethod = "requires_payment_method"
	ProviderPIRequiresConfirmation  = "requires_confirmation"
	ProviderPIRequiresAction        = "requires_action"
	ProviderPIProcessing            = "processing"
	ProviderPIRequiresCapture       = "requires_capture"
	ProviderPISucceeded             = "succeeded"
	ProviderPICanceled              = "canceled"
)

// Invoice is one bill to a customer: its totals, its status, the state of
// its payment and its tax.
type Invoice struct {
	ID             string               `json:"id"`
	TenantID       string               `json:"tenant_id,omitempty"`
	CustomerID     string               `json:"customer_id"`
	SubscriptionID string               `json:"subscription_id"`
	InvoiceNumber  string               `json:"invoice_number"`
	Status         InvoiceStatus        `json:"status"`
	PaymentStatus  InvoicePaymentStatus `json:"payment_status"`
	Currency       string               `json:"currency"`
	SubtotalCents  int64                `json:"subtotal_cents"`
	DiscountCents  int64                `json:"discount_cents"`
	// TaxFacts is what the tax calculation produced. Embed it without a tag,
	// so its fields stay top-level in the JSON
	// (TestInvoiceTaxFactsWireCompat).
	TaxFacts
	// TaxTransactionID is the provider's ID of the tax as it was reported at
	// finalize (Stripe: tx_…). A credit note's reversal needs it. It is empty
	// until the tax is reported, and for a provider that records nothing
	// (none, manual).
	TaxTransactionID string `json:"tax_transaction_id,omitempty"`
	// TaxInclusive is whether the invoice's prices include tax. A subscription
	// invoice records the setting its lines were priced under; a manual
	// invoice records the setting at create. Nothing updates it after.
	// Finalize computes the invoice's tax in these terms. Read-only on the
	// API, and in the invoice and payment webhooks.
	TaxInclusive bool `json:"tax_inclusive"`

	// The PaymentAnomaly* fields say that money came in that does not fit
	// (ADR-068): the event's name, the payment, and what Stripe took. There is
	// room for one, and the last one wins. The dashboard shows a critical
	// notice for it, on a paid or void invoice too.
	PaymentAnomalyKind            string `json:"payment_anomaly_kind,omitempty"`
	PaymentAnomalyPaymentIntentID string `json:"payment_anomaly_payment_intent_id,omitempty"`
	PaymentAnomalyCapturedCents   int64  `json:"payment_anomaly_captured_cents,omitempty"`
	// TaxNextRetryAt is when to try again to report or reverse this invoice's
	// tax, after that failed (invoice.DeferTaxWork). The wait is an eighth of
	// the time since the invoice last changed, from 1 to 12 hours. It is
	// cleared once that is done. A draft has none.
	TaxNextRetryAt *time.Time `json:"tax_next_retry_at,omitempty"`
	// TaxReversedAt is when the reported tax was reversed after a void, or
	// found to have nothing left to reverse. Nil on a voided invoice with a
	// TaxTransactionID means that it still has to be: RetryPendingTaxReversal
	// looks for those.
	TaxReversedAt *time.Time `json:"tax_reversed_at,omitempty"`
	// PaymentCardBrand and PaymentCardLast4 are the card that paid, as Stripe
	// gives it. The timeline shows them (ADR-020). They are empty when the
	// invoice was not paid by card, or the card could not be read.
	PaymentCardBrand string `json:"payment_card_brand,omitempty"`
	PaymentCardLast4 string `json:"payment_card_last4,omitempty"`
	// Attention is what the invoice needs from the operator, and nil when it
	// needs nothing. classifyInvoiceAttention in package invoice works it out
	// on each read; it is never stored (ADR-009).
	Attention           *Attention `json:"attention,omitempty"`
	TotalAmountCents    int64      `json:"total_amount_cents"`
	AmountDueCents      int64      `json:"amount_due_cents"`
	AmountPaidCents     int64      `json:"amount_paid_cents"`
	CreditsAppliedCents int64      `json:"credits_applied_cents"`
	BillingPeriodStart  time.Time  `json:"billing_period_start"`
	BillingPeriodEnd    time.Time  `json:"billing_period_end"`
	// BillingTimezone is the timezone in which the invoice's dates are shown.
	// It is copied when the invoice is made (ADR-077) and never changes, so
	// the dates stay the same when the tenant changes theirs. Some older rows
	// have none, and use the tenant's.
	BillingTimezone string `json:"billing_timezone,omitempty"`
	// BillToSnapshot and SupplierSnapshot are the buyer and the seller as they
	// were when the invoice was issued (ADR-109). They are nil on a draft and
	// on an invoice from before migration 0177, and those show today's
	// details.
	BillToSnapshot   *DocumentBillTo   `json:"bill_to_snapshot,omitempty"`
	SupplierSnapshot *DocumentSupplier `json:"supplier_snapshot,omitempty"`
	// BillingPeriodDisplay is the period for people, with its last day
	// included: "Jun 1, 2028 – Jun 30, 2028" (ADR-058). It is worked out on
	// each read, and empty when there is no period. Show this text as it is,
	// so that the PDF and the dashboard agree. BillingPeriodStart and
	// BillingPeriodEnd keep the exact times, and the end is not included in
	// those.
	BillingPeriodDisplay string     `json:"billing_period_display,omitempty"`
	IssuedAt             *time.Time `json:"issued_at,omitempty"`
	DueAt                *time.Time `json:"due_at,omitempty"`
	PaidAt               *time.Time `json:"paid_at,omitempty"`
	VoidedAt             *time.Time `json:"voided_at,omitempty"`
	UncollectibleAt      *time.Time `json:"uncollectible_at,omitempty"`
	// StripePaymentIntentID is the Stripe payment of the latest charge. It is
	// empty when none was sent, and when the invoice was paid outside Stripe.
	StripePaymentIntentID string `json:"stripe_payment_intent_id,omitempty"`
	// PaidOutOfBand is true when the operator recorded a payment made outside
	// Hardcount, such as a bank transfer (RecordOfflinePayment). There is then
	// no Stripe payment, which a CHECK makes sure of, and no card to refund.
	PaidOutOfBand     bool   `json:"paid_out_of_band"`
	LastPaymentError  string `json:"last_payment_error,omitempty"`
	AutoChargePending bool   `json:"auto_charge_pending,omitempty"`
	// InvoiceEmailedAt is when the billing run emailed the invoice because no
	// card could pay it. It is set once the email is queued, so the next run
	// sends no other. An operator's "Email invoice" does not set it. The
	// answer to a finalize request has it, so the dashboard's "Save & send"
	// knows not to send the same email again.
	InvoiceEmailedAt *time.Time `json:"invoice_emailed_at,omitempty"`
	// ChargeAttemptSeq is the charge counter, which is part of the Stripe
	// idempotency key (payment.ChargeIdempotencyKey). charge_hold.go says what
	// moves it. The API does not show it.
	ChargeAttemptSeq int64 `json:"-"`

	// ProviderPaymentStatus is Stripe's status of the payment when the
	// reconciler last asked, and ProviderSyncedAt when that was. They show the
	// operator what a payment waits for, and let the reconciler take the least
	// recently checked first. PaymentStatus alone says whether the invoice is
	// paid: never decide about money by these.
	//
	// Empty means Stripe was never asked. It does not mean that the payment is
	// going well.
	ProviderPaymentStatus string     `json:"provider_payment_status,omitempty"`
	ProviderSyncedAt      *time.Time `json:"provider_synced_at,omitempty"`

	// PublicToken is the secret in the address of the invoice's payment page.
	// An invoice gets it at finalize, and a top-up when it is made, because
	// the customer pays it there. Other drafts have none. The
	// rotate-public-token call replaces one that has leaked.
	PublicToken        string `json:"public_token,omitempty"`
	NetPaymentTermDays int    `json:"net_payment_term_days"`
	Memo               string `json:"memo,omitempty"`
	// Footer is the tenant's footer text as it was when the invoice was issued
	// (ADR-109). It is empty on a draft, and when there was none.
	Footer    string    `json:"footer,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// BillingReason says what made this invoice. It is set then and never
	// changes.
	BillingReason InvoiceBillingReason `json:"billing_reason,omitempty"`
	// CustomerStarted is true for a top-up that the customer started from
	// their cost page. It never changes. One that is left unpaid is withdrawn
	// (CustomerTopupAbandonAfter).
	CustomerStarted bool `json:"customer_started"`
}

// CustomerTopupAbandonAfter is how long a top-up the customer started waits
// for its payment. The first hourly billing run after it withdraws the
// top-up, unless a payment may be under way on it
// (invoice.Service.WithdrawAbandonedTopups).
const CustomerTopupAbandonAfter = 2 * time.Hour

// InvoiceLineItemType is what a line bills: usage, an add-on or a base fee.
// Billing writes no base fee now. Older invoices have them, and an operator
// may add one by hand.
type InvoiceLineItemType string

const (
	LineTypeBaseFee InvoiceLineItemType = "base_fee"
	LineTypeUsage   InvoiceLineItemType = "usage"
	LineTypeAddOn   InvoiceLineItemType = "add_on"
)

// InvoiceTax is the tax worked out for an operator's draft. Finalize writes it
// in the transaction that issues the invoice.
type InvoiceTax struct {
	TaxFacts
	// SubtotalCents - DiscountCents + TaxAmountCents is TotalAmountCents. When
	// the prices include tax, the subtotal is the prices with the tax taken out.
	SubtotalCents, DiscountCents, TotalAmountCents int64
	// Lines are the invoice's lines with their tax. Each keeps the amount the
	// operator entered.
	Lines []InvoiceLineItem
	// Buyer is the billing profile the tax was worked out from, empty when the
	// customer has none. The invoice prints its address and tax ID.
	Buyer CustomerBillingProfile
}

// InvoiceLineItem is one line of an invoice: what it bills, its quantity
// and price, its amount and its tax.
type InvoiceLineItem struct {
	ID        string              `json:"id"`
	InvoiceID string              `json:"invoice_id"`
	TenantID  string              `json:"tenant_id,omitempty"`
	LineType  InvoiceLineItemType `json:"line_type"`
	MeterID   string              `json:"meter_id,omitempty"`
	// MeterUnit is the meter's unit ("tokens", "seconds"), copied to a usage
	// line when it is written, so that editing the meter does not change old
	// invoices. MeterUnitDisplayScale uses it to show a token rate for 1M
	// tokens. It is empty on other lines and on some older ones.
	MeterUnit   string `json:"meter_unit,omitempty"`
	Description string `json:"description"`
	// Quantity and QuantityDecimal are the line's quantity as stored: in whole
	// units, and exactly. QuantityDecimal is zero on a line that has only
	// whole units. Use ExactQuantity, which the API sends as `quantity`.
	Quantity        int64           `json:"-"`
	QuantityDecimal decimal.Decimal `json:"-"`
	// UnitAmountCents is the price of a unit in whole cents. A rate below a
	// cent is 0 here, so the API sends DisplayUnitAmountDecimal instead, as
	// `unit_amount_decimal`.
	UnitAmountCents int64   `json:"-"`
	AmountCents     int64   `json:"amount_cents"`
	TaxRate         float64 `json:"tax_rate"` // Percent rate (4-decimal precision). ADR-042/043.
	TaxAmountCents  int64   `json:"tax_amount_cents"`
	TaxJurisdiction string  `json:"tax_jurisdiction,omitempty"`
	TaxCode         string  `json:"tax_code,omitempty"`
	// TaxabilityReason is why the line is taxed as it is: Stripe's word, such
	// as "standard_rated" or "customer_exempt", or one of ours
	// (TaxReasonPaidFromCredit, TaxReasonPrepaidCreditPurchase). The dashboard
	// shows it, and the PDF explains a line without tax. It is empty for the
	// other tax providers.
	TaxabilityReason string `json:"tax_reason,omitempty"`
	TotalAmountCents int64  `json:"total_amount_cents"`
	Currency         string `json:"currency"`
	// PriceID is the plan price that billed a usage line, and DimensionMatch
	// the events that price takes (ADR-130 §16). Empty on other lines.
	PriceID        string            `json:"price_id,omitempty"`
	DimensionMatch map[string]string `json:"dimension_match,omitempty"`
	// NominalUnitAmountDecimal is the rate the line was billed at, in cents,
	// as set on the price: 0.0003 for a token. Dividing the amount by the
	// quantity gives another figure, because the amount is rounded to a cent.
	//
	// It is saved when the line is built. Do not read it from the price later:
	// an edit keeps the price's ID, so that would give the newest rate
	// (ADR-054).
	//
	// It is nil on a line without one set rate, and the divided figure is then
	// shown:
	//   - a base fee or a part of one;
	//   - usage on graduated or package prices, from before migration 00277;
	//   - an add-on, a discount or tax, whose whole-cent price is exact
	//     already.
	//
	// The API sends it only as part of unit_amount_decimal
	// (DisplayUnitAmountDecimal).
	NominalUnitAmountDecimal *decimal.Decimal `json:"-"`
	BillingPeriodStart       *time.Time       `json:"billing_period_start,omitempty"`
	BillingPeriodEnd         *time.Time       `json:"billing_period_end,omitempty"`
	CreatedAt                time.Time        `json:"created_at"`

	// CommitGrantedCents is the credit this line sells (ADR-078), and nil on
	// any other line. Paying the top-up grants it. It can differ from
	// AmountCents, as when $10k of credit is sold for $9k. Only the one line
	// of a top-up may have it; the code and a CHECK make sure of that.
	CommitGrantedCents *int64 `json:"commit_granted_cents,omitempty"`
	// CreditValidDays is for how many days after the payment the bought credit
	// can be used, copied from the tenant's setting when the top-up is made.
	// Nil means it never expires. It is a number of days and not a date, so a
	// late payment still gets all of them.
	CreditValidDays *int `json:"credit_valid_days,omitempty"`
}

// IsCommitLine reports whether this line sells credit.
func (li InvoiceLineItem) IsCommitLine() bool {
	return li.CommitGrantedCents != nil && *li.CommitGrantedCents > 0
}

// TopupCredit is the credit a top-up sells, as its email, hosted page and
// receipt show it: the amount granted, and how many days it stays usable
// after the payment (nil: it never expires).
type TopupCredit struct {
	CreditCents int64
	ValidDays   *int
}

// TopupPay is what the customer pays for an unpaid top-up: the total, and the
// tax in it with the tax's name, so its offer can say "$120.00 ($100.00 plus
// $20.00 VAT)". TaxCents is 0 for a top-up with no tax.
type TopupPay struct {
	TotalCents int64
	TaxCents   int64
	TaxName    string
}

// TopupPayOf is what the customer pays for the unpaid top-up inv.
func TopupPayOf(inv Invoice) TopupPay {
	return TopupPay{TotalCents: inv.AmountDueCents, TaxCents: inv.TaxAmountCents, TaxName: inv.TaxName}
}

// TopupCreditOf reads a top-up's credit from its commit line; ok is false
// when no line is one.
func TopupCreditOf(items []InvoiceLineItem) (TopupCredit, bool) {
	for _, li := range items {
		if li.IsCommitLine() {
			return TopupCredit{CreditCents: *li.CommitGrantedCents, ValidDays: li.CreditValidDays}, true
		}
	}
	return TopupCredit{}, false
}

// CreditValidityLine says how long bought credit stays usable after its
// payment, in days: the grant expires that many days after the payment, and a
// count of months would be a day off across a 29 February.
func CreditValidityLine(validDays *int) string {
	switch {
	case validDays == nil:
		return "It never expires."
	case *validDays == 1:
		return "It is valid for 1 day after payment."
	default:
		return fmt.Sprintf("It is valid for %d days after payment.", *validDays)
	}
}

// CreditExpiryLine says how long a paid top-up's credit stays usable, from
// its grant's expiry (nil: never), as of now, in the invoice's zone loc.
func CreditExpiryLine(expiresAt *time.Time, now time.Time, loc *time.Location) string {
	switch {
	case expiresAt == nil:
		return "It never expires."
	case expiresAt.Before(now):
		return "It expired on " + expiresAt.In(loc).Format("Jan 2, 2006") + "."
	default:
		return "It expires on " + expiresAt.In(loc).Format("Jan 2, 2006") + "."
	}
}

// TaxReasonPrepaidCreditPurchase is the tax_reason of a top-up line from when
// buying credit was not taxed and the usage was (ADR-078). Nothing writes it
// now. Older invoices have it, to explain the missing tax.
const TaxReasonPrepaidCreditPurchase = "prepaid_credit_purchase"

// TaxReasonPaidFromCredit is the tax_reason of a usage line. It has no tax,
// because the credit that pays it was taxed when it was bought (ADR-078). The
// PDF says so.
const TaxReasonPaidFromCredit = "paid_from_prepaid_credit"

// TopupTax is a top-up's line with its tax, worked out before the top-up is
// saved. Saving the top-up links it to its tax_calculations row.
type TopupTax struct {
	Line          InvoiceLineItem
	SubtotalCents int64
	TaxFacts
	CalculationRecordID string
}

// effectiveUnitAmountDecimal is the line's amount divided by its quantity
// (EffectiveUnitAmountDecimalFor).
func (li InvoiceLineItem) effectiveUnitAmountDecimal() decimal.Decimal {
	return EffectiveUnitAmountDecimalFor(li.AmountCents, li.ExactQuantity())
}

// ExactQuantity is the line's quantity: the stored decimal when the line has
// one, else the stored integer. It is the line's `quantity` on the wire, and
// the value the dashboard, the hosted page and the PDF show.
func (li InvoiceLineItem) ExactQuantity() decimal.Decimal {
	if !li.QuantityDecimal.IsZero() {
		return li.QuantityDecimal
	}
	return decimal.NewFromInt(li.Quantity)
}

// EffectiveUnitAmountDecimalFor returns the price of a unit in cents, as
// amount divided by quantity, to 12 decimal places. 1000 units for $3.00 give
// 0.3. It works for a line without one set rate too. It returns 0 when
// quantity is 0 or less.
func EffectiveUnitAmountDecimalFor(amountCents int64, quantity decimal.Decimal) decimal.Decimal {
	if quantity.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero
	}
	return decimal.NewFromInt(amountCents).DivRound(quantity, 12)
}

// DisplayUnitAmountDecimal is the price of a unit to show, in cents: the rate
// the line was billed at, or else its amount divided by its quantity. The API,
// the payment page and the PDF all show this one (ADR-054).
func (li InvoiceLineItem) DisplayUnitAmountDecimal() decimal.Decimal {
	if li.NominalUnitAmountDecimal != nil {
		return *li.NominalUnitAmountDecimal
	}
	return li.effectiveUnitAmountDecimal()
}

// MarshalJSON sends ExactQuantity as `quantity` and DisplayUnitAmountDecimal
// as `unit_amount_decimal`.
func (li InvoiceLineItem) MarshalJSON() ([]byte, error) {
	type alias InvoiceLineItem
	return json.Marshal(struct {
		alias
		Quantity          string `json:"quantity"`
		UnitAmountDecimal string `json:"unit_amount_decimal"`
	}{alias(li), li.ExactQuantity().String(), li.DisplayUnitAmountDecimal().String()})
}
