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
	// InvoiceUncollectible marks an invoice that no further collection is
	// attempted on, while it stays in financial reporting. These are
	// Stripe's standard semantics. It differs from Voided, which annuls the
	// invoice. Nothing sets it now: invoices written off on v0.12.0 or earlier
	// keep it, and can still be voided or paid.
	InvoiceUncollectible InvoiceStatus = "uncollectible"
)

// InvoiceBillingReason classifies the trigger that produced an invoice. It
// mirrors Stripe's invoice.billing_reason. The invoices table stores it as
// nullable, and older rows are NULL.
//
// SubscriptionCycle is the invoice the cycle scan emits at the end of a
// natural period. SubscriptionCreate is the day-1 invoice earlier releases
// issued; nothing issues one now. Manual is a standalone invoice an operator
// creates. Topup is a draft that sells prepaid credit: its one line is a
// commit line, and it is issued when it is paid.
type InvoiceBillingReason string

const (
	BillingReasonSubscriptionCycle InvoiceBillingReason = "subscription_cycle"
	// BillingReasonSubscriptionCreate is the day-1 invoice earlier releases
	// issued for a plan's base fee billed in advance. Nothing issues one now;
	// the stored ones keep it.
	BillingReasonSubscriptionCreate InvoiceBillingReason = "subscription_create"
	// BillingReasonSubscriptionCancel is the final invoice of a plan that
	// ends or moves mid-period. It covers the usage from
	// current_period_start to canceled_at.
	// It is distinct from subscription_cycle, so reporting and the dashboard
	// can label it as a true-up at cancel, not a normal cycle close.
	BillingReasonSubscriptionCancel InvoiceBillingReason = "subscription_cancel"
	// BillingReasonSubscriptionUpdate is the invoice an earlier release cut
	// when a subscription's items changed in the middle of a period. Nothing
	// writes it now; the invoices that carry it keep it, and it still keeps
	// them out of the period's one-invoice slot.
	BillingReasonSubscriptionUpdate InvoiceBillingReason = "subscription_update"
	BillingReasonManual             InvoiceBillingReason = "manual"
	// BillingReasonThreshold is the invoice an earlier release issued in the
	// middle of a period when a subscription's spend threshold was crossed.
	// Nothing writes it now; the invoices that carry it keep it.
	BillingReasonThreshold InvoiceBillingReason = "threshold"
	BillingReasonTopup     InvoiceBillingReason = "topup"
)

// InvoicePaymentStatus is the state of collecting an invoice's payment.
type InvoicePaymentStatus string

const (
	PaymentPending   InvoicePaymentStatus = "pending"
	PaymentSucceeded InvoicePaymentStatus = "succeeded"
	PaymentFailed    InvoicePaymentStatus = "failed"
	// PaymentUnknown marks an invoice whose charge was sent to Stripe and has
	// no result yet: Stripe is still working on it, or its answer was lost (a
	// 5xx, a timeout, a crash). Every charge writes it before the confirm. The
	// webhook settles it, or the reconciler does by asking Stripe after a
	// cool-off window.
	PaymentUnknown InvoicePaymentStatus = "unknown"
)

// IsInFlight reports whether a charge attempt is still settling: its result is
// not known, so neither is the captured amount. This is the one definition of
// "in flight".
//
// A path that changes an invoice refuses or waits while this is true: crediting
// or re-charging an invoice with an open payment strands captured money, or
// reverses tax on a sale that may still complete. Void and offline payment are
// the exception, once the charge's hold has ended, but not on an unpaid top-up
// (PaymentBlocksAction).
//
// Code outside this file asks Invoice.PaymentInFlight instead, which answers
// for the whole invoice row. A test in internal/arch enforces that.
func (s InvoicePaymentStatus) IsInFlight() bool {
	return s == PaymentUnknown
}

// PaymentInFlight reports whether a payment may be open on this invoice: one
// that may still take money, so its outcome is not known yet. Every action
// that must refuse or wait while that is true asks here. These are void,
// offline payment, credit notes, Collect, invoice emails and the hosted Pay
// button.
//
// The answer is the payment status alone (IsInFlight). It does not read the
// charge hold, which a charge writes on the invoice before its PaymentIntent
// is there. PaymentBlocksActionHeld adds the hold for void and offline
// payment.
func (i Invoice) PaymentInFlight() bool {
	return i.PaymentStatus.IsInFlight()
}

// OperatorComposed reports whether an operator made the invoice (POST
// /v1/invoices), not billing for a subscription. BillingReasonManual is the
// stamp Create writes; an empty reason is a draft written before the stamp
// existed, and counts as an operator's too. An operator's draft takes lines
// and computes its tax at finalize, and its lines keep the amounts entered.
func (i Invoice) OperatorComposed() bool {
	return i.BillingReason == "" || i.BillingReason == BillingReasonManual
}

// PaidFromCreditOnly reports whether the invoice is a usage invoice: it bills
// a subscription's usage. It is the one kind credit pays (ADR-088's
// 2026-12-09 amendment), and credit is the only thing that pays one still
// being collected: no card is charged and no payment is recorded for it,
// because the tax was charged when the credit was bought (ADR-078's
// 2026-12-09 amendment). What credit does not cover is taken from the
// customer's next credit purchase, so it stays queued until credit settles it
// or it is voided. An operator's invoice and a top-up are paid in money,
// never from credit. Every place that applies credit, charges a card, records
// a payment or offers to asks this.
func (i Invoice) PaidFromCreditOnly() bool {
	return !i.OperatorComposed() && i.BillingReason != BillingReasonTopup
}

// AwaitingCredit reports whether credit does not cover a usage invoice yet: it
// is open with an amount due, which the customer's next credit purchase pays
// first. The hosted page, the PDF and the dashboard then say so, in place of
// "paid from prepaid credit" or a due date.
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

// InvoiceAlreadyPaidCode is the refusal of a payment or a settle on an
// invoice that is already paid: Collect payment's 409 code, which the
// collector reads as "another writer paid it first".
const InvoiceAlreadyPaidCode = "invoice_already_paid"

// ErrCreditNotApplied marks a collect from credit that failed in the credit
// apply, before the settle. The collector leaves that invoice for its next
// run, as a failed apply wrote nothing; a failure after it is an error the
// run counts.
var ErrCreditNotApplied = errors.New("the customer's credit could not be applied")

// UnpaidTopup reports whether the invoice is a top-up not yet paid: a draft
// with no number that a payment issues and pays in one transaction. It is the
// one draft a payment can be taken for (OpenForPayment).
func (i Invoice) UnpaidTopup() bool {
	return i.Status == InvoiceDraft && i.BillingReason == BillingReasonTopup
}

// VoidedBeforeIssue reports whether a voided invoice was voided as a draft:
// it has no BillToSnapshot, which only issuing writes. Its IssuedAt and DueAt,
// if it has them, are a draft's: an operator's draft gets both when it is
// made, a top-up none. The PDF prints "Never issued" in place of both, and
// Activity shows no "finalized" row.
// An invoice issued before migration 0177 and voided later has no
// BillToSnapshot either, and reads the same.
func (i Invoice) VoidedBeforeIssue() bool {
	return i.Status == InvoiceVoided && i.BillToSnapshot == nil
}

// OpenForPayment reports whether a payment may be taken for the invoice:
// a finalized one, or an unpaid top-up. A top-up's tax is always ok: the
// constraint invoices_topup_tax_ok holds it.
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

// PaymentToRefundSQL is the invoices, under alias, with a payment the operator
// still has to refund in Stripe: HasPaymentToReturn, and the refunds of that
// payment that succeeded add up to less than it took. A refund that fails
// later stops counting, so the invoice comes back.
//
// A payment the customer's bank took back in a lost dispute is out: Stripe
// refuses a refund of it. An amount of 0 is one the caller did not know; any
// refund of it counts as all of it.
//
// The invoice's notice, the invoice list's payment_to_refund filter and Home
// all read this one rule.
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

// HasCardPayment reports whether this invoice's settled money is refundable to
// a card: a Stripe PaymentIntent backs it. False for a never-charged invoice,
// one paid by credits or with nothing due, and one paid out of band
// (PaidOutOfBand).
//
// It is the one answer to "can money go back the way it came?". A bare
// emptiness check gives the same answer, because the PaymentIntent column
// holds only Stripe's IDs, and an offline payment leaves it empty (migration
// 00203 refuses anything else).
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

// CardRefundableCents is what the card that paid the invoice has left, in
// arithmetic: what it settled, less committedCents, what has gone or may
// still go back to it (CardRefundsSQL). It is zero when no card backs the
// payment. It checks that a refund fits, one already made included; whether
// Hardcount may send one more (not after a lost dispute) is the sending
// path's own guard.
//
// Example: paid 100.00 by card; a note's card refund of 30.00 succeeded,
// another's of 20.00 failed (it still counts, since a retry may send it), and
// a refund of 15.00 made in Stripe is held by no note. The card has
// 100.00 − (50.00 + 15.00) = 35.00 left.
func (i Invoice) CardRefundableCents(committedCents int64) int64 {
	if !i.HasCardPayment() {
		return 0
	}
	return max(0, i.AmountPaidCents-committedCents)
}

// CardRefundsSQL is the one definition of what has gone, or may still go,
// back to the card that paid an invoice, as two columns for the invoice row
// aliased inv:
//
//   - notes_cents: the card refunds of its credit notes not voided, failed
//     ones too, since a retry may send them; a note that holds a refund made
//     in Stripe counts it here, once;
//   - stripe_cents: the refunds made in Stripe of the invoice's payment that
//     no note holds and that moved or may move money (succeeded, pending,
//     requires_action), whatever the operator decided about them.
//
// except is a placeholder for a refund made in Stripe to leave out (the one a
// caller is recording), or NULL. The credit-note caps and the doctor check
// read it.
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

// Provider PaymentIntent statuses, verbatim from Stripe: the status a read of
// a PaymentIntent returns (payment.PaymentIntentResult.Status), and the value
// stored in Invoice.ProviderPaymentStatus. The payment reconciler decides
// from this status whether a charge was paid, failed or is still open, and
// ConfirmPaymentIntent reads it when Stripe refuses a confirm for the
// PaymentIntent's state.
const (
	ProviderPIRequiresPaymentMethod = "requires_payment_method"
	ProviderPIRequiresConfirmation  = "requires_confirmation"
	ProviderPIRequiresAction        = "requires_action"
	ProviderPIProcessing            = "processing"
	ProviderPIRequiresCapture       = "requires_capture"
	ProviderPISucceeded             = "succeeded"
	ProviderPICanceled              = "canceled"
)

// InvoiceTaxStatus says whether an invoice's tax calculation failed and must
// run again. ok is the normal case: a draft starts ok, and stays ok when
// finalize's calculation succeeds, whatever the provider (none, manual or
// stripe_tax), a $0 exempt or reverse-charge result included. pending means
// the calculation failed; tax_error_code says why. Finalize calculates it
// again and is refused while it still fails.
//
// Sending a wrong tax amount creates audit and compliance exposure, so the
// invoice stays a draft and never silently falls back to an incorrect rate.
type InvoiceTaxStatus string

const (
	InvoiceTaxOK      InvoiceTaxStatus = "ok"
	InvoiceTaxPending InvoiceTaxStatus = "pending"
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
	// TaxFacts is the 13-field tax-calculation bundle. It is embedded
	// untagged, so its JSON keys sit flat on the invoice, byte for byte as
	// the flat fields it replaced (TestInvoiceTaxFactsWireCompat pins this).
	// tax_facts.go says why this is one shared type and not hand-copied
	// mirrors.
	TaxFacts
	// TaxTransactionID is the committed upstream transaction reference
	// (Stripe Tax: tx_xxx), captured at finalize. It is the provider's
	// durable record of the tax decision, and the handle the provider needs
	// for a later reversal when a credit note is issued against this
	// invoice. It is empty for providers without durable state (none,
	// manual), and for invoices whose finalize has not committed tax yet. It
	// belongs to the invoice's lifecycle, so it is not part of TaxFacts on
	// purpose: Commit writes it, and the calculation does not produce it.
	TaxTransactionID string `json:"tax_transaction_id,omitempty"`
	// TaxInclusive is whether the invoice's prices include tax. A subscription
	// invoice records the setting its lines were priced under; a manual
	// invoice records the setting at create, and lines added later are in its
	// terms. The one INSERT writes it and nothing updates it after. Finalize
	// computes the invoice's tax in these terms. Read-only on
	// the API, and in the invoice and payment webhooks.
	TaxInclusive bool `json:"tax_inclusive"`

	// The PaymentAnomaly* fields are the durable marker of an anomaly on the
	// settle path (ADR-068). Kind is the per-cause event name
	// (payment.duplicate_charge, payment.amount_mismatch or
	// payment.received_on_voided_invoice). The PaymentIntent ID is the
	// offending PaymentIntent, and captured is the amount Stripe took. There
	// is one slot, and the last anomaly wins. It drives the Critical
	// attention banner, even on terminal invoices.
	PaymentAnomalyKind            string `json:"payment_anomaly_kind,omitempty"`
	PaymentAnomalyPaymentIntentID string `json:"payment_anomaly_payment_intent_id,omitempty"`
	PaymentAnomalyCapturedCents   int64  `json:"payment_anomaly_captured_cents,omitempty"`
	// TaxNextRetryAt is the next attempt of a tax commit or tax reversal that
	// failed in its sweep (invoice.DeferTaxWork), on an invoice past draft:
	// an eighth of the time since the invoice's last write, at least 1 hour
	// and at most 12 hours. It is cleared when the tax transaction is
	// recorded or the reversal is stamped. A draft has none.
	TaxNextRetryAt *time.Time `json:"tax_next_retry_at,omitempty"`
	// TaxReversedAt records when the upstream tax transaction was reversed
	// on void (or on a write-off before ADR-111), or when there was nothing
	// left to reverse. NULL on a voided stripe_tax invoice that
	// still carries a TaxTransactionID means the reversal is not confirmed
	// yet. RetryPendingTaxReversal keys on this to re-drive a failed
	// reversal, as the #267 commit reconciler does for commits (migration
	// 0122).
	TaxReversedAt *time.Time `json:"tax_reversed_at,omitempty"`
	// PaymentCardBrand and PaymentCardLast4 record the card that settled
	// this invoice. They are filled at payment_intent.succeeded, by looking
	// up the PaymentIntent's payment_method in the payment_methods table.
	// They are empty when the payment method is unknown to us (one-off
	// Checkout cards). The activity timeline shows them as a sub-line on the
	// "Invoice paid" row (migration 0077, ADR-020).
	PaymentCardBrand string `json:"payment_card_brand,omitempty"`
	PaymentCardLast4 string `json:"payment_card_last4,omitempty"`
	// Attention is the one "needs operator attention" field, computed on
	// read by classifyInvoiceAttention in internal/invoice. It is never stored. It is always
	// derived from the durable fields above (tax_status, tax_error_code,
	// payment_status, last_payment_error) plus due_at. It is nil when the
	// invoice is healthy (terminal, or no failure mode active).
	// docs/adr/009-invoice-attention.md has the wire-shape contract.
	Attention *Attention `json:"attention,omitempty"`
	// RecoveryWarning is what an operator must know before recording an
	// offline payment on a written-off invoice. It names a consequence that
	// will go unreconciled, and it is not a refusal. It is nil when there is
	// nothing to say.
	RecoveryWarning     *PaymentBlock `json:"recovery_warning,omitempty"`
	TotalAmountCents    int64         `json:"total_amount_cents"`
	AmountDueCents      int64         `json:"amount_due_cents"`
	AmountPaidCents     int64         `json:"amount_paid_cents"`
	CreditsAppliedCents int64         `json:"credits_applied_cents"`
	BillingPeriodStart  time.Time     `json:"billing_period_start"`
	BillingPeriodEnd    time.Time     `json:"billing_period_end"`
	// BillingTimezone is the IANA timezone the invoice's dates are shown in,
	// normally the one whose midnights bound its period. It is copied from the
	// subscription's snapshot (ADR-077) when the invoice is created, and it
	// never changes after that. BillingPeriodDisplay is computed in this zone,
	// not the live tenant timezone, so its days stay the same even after a
	// tenant changes its timezone. Manual invoices stamp the org zone at
	// creation too. It is empty only on older rows: engine rows written before
	// migration 0134, and manual rows written before manual invoices stamped
	// it. The read path then falls back to the live tenant timezone.
	BillingTimezone string `json:"billing_timezone,omitempty"`
	// BillToSnapshot and SupplierSnapshot are the buyer and seller details
	// this invoice was issued with (ADR-109), written in the transaction that
	// took it out of draft. Nil on drafts, which render live, and on invoices
	// issued before migration 0177, which keep rendering live because nothing
	// records what they showed.
	BillToSnapshot   *DocumentBillTo   `json:"bill_to_snapshot,omitempty"`
	SupplierSnapshot *DocumentSupplier `json:"supplier_snapshot,omitempty"`
	// BillingPeriodDisplay is the period as people read it, ending on the
	// inclusive last covered day ("Jun 1, 2028 – Jun 30, 2028"). It shows
	// dates only, in the tenant timezone, which is the industry-standard
	// period display (ADR-058). It is computed on read and never stored. The
	// raw half-open BillingPeriodStart and BillingPeriodEnd above stay as
	// they are (the SDK contract). It is empty for one-off and no-period
	// invoices, so callers leave out the period row. Every surface that shows
	// the period (PDF, dashboard, list) shows this one value as is, so the Go
	// and TS code cannot drift apart. The hosted invoice page shows no
	// period, but its linked PDF does.
	BillingPeriodDisplay string     `json:"billing_period_display,omitempty"`
	IssuedAt             *time.Time `json:"issued_at,omitempty"`
	DueAt                *time.Time `json:"due_at,omitempty"`
	PaidAt               *time.Time `json:"paid_at,omitempty"`
	VoidedAt             *time.Time `json:"voided_at,omitempty"`
	UncollectibleAt      *time.Time `json:"uncollectible_at,omitempty"`
	// StripePaymentIntentID is the Stripe PaymentIntent behind the invoice's
	// latest charge, and only that: empty when no charge was sent, and for an
	// invoice paid out of band.
	StripePaymentIntentID string `json:"stripe_payment_intent_id,omitempty"`
	// PaidOutOfBand is set when the operator recorded the payment as made
	// outside Hardcount (RecordOfflinePayment: a bank transfer, a cheque,
	// cash). It is Stripe's paid_out_of_band. Such an invoice has no
	// PaymentIntent (a CHECK enforces both), so there is no card to refund.
	PaidOutOfBand     bool   `json:"paid_out_of_band"`
	LastPaymentError  string `json:"last_payment_error,omitempty"`
	AutoChargePending bool   `json:"auto_charge_pending,omitempty"`
	// InvoiceEmailedAt is the send-once marker for the invoice email that the
	// auto-charge collector sends when no card can pay the invoice. It is
	// stamped after the email is queued, and checked so the next visit sends
	// nothing more. An operator's "Email invoice" does not stamp it. The
	// finalize response carries it, so "Save & send" can skip its own send
	// when the collector already emailed the invoice.
	InvoiceEmailedAt *time.Time `json:"invoice_emailed_at,omitempty"`
	// ChargeAttemptSeq seeds the Stripe charge idempotency key
	// (payment.ChargeIdempotencyKey). charge_hold.go says what moves it. It
	// is never serialized: it is part of how a charge is sent, not invoice
	// data an operator reads.
	ChargeAttemptSeq int64 `json:"-"`

	// ProviderPaymentStatus is Stripe's verbatim PaymentIntent status at the
	// last reconciler poll, and ProviderSyncedAt is when we looked (migration
	// 0167). They are observations. PaymentStatus stays the authoritative
	// money state. These fields never override it, and nothing derives money
	// from them.
	//
	// Without them, a payment waiting on the customer looks the same as one
	// settling normally. Recording them lets the sweep rotate instead of
	// sticking on a frozen row. It lets the banner say "waiting on the
	// customer since <date>" instead of promising resolution. And it lets
	// the gate offer a cancel when the provider itself, not a guess here,
	// says no money moved.
	//
	// Empty or zero means never polled: every row from before 0167, and
	// every invoice whose payment has not been in flight long enough for a
	// sweep. Treat unknown-because-unpolled as "no information", never as
	// "not stuck".
	ProviderPaymentStatus string     `json:"provider_payment_status,omitempty"`
	ProviderSyncedAt      *time.Time `json:"provider_synced_at,omitempty"`

	// PublicToken is the credential in the hosted invoice URL, like Stripe's
	// hosted_invoice_url. An invoice gets it when it is finalized. An unpaid
	// top-up gets it when it is created, since its hosted page is how the
	// customer pays it. Other drafts have an empty token. The
	// rotate-public-token endpoint replaces it if the URL ever leaks. It is
	// left out of the JSON when empty, so list responses stay clean on older
	// invoices that were never given one.
	PublicToken        string `json:"public_token,omitempty"`
	NetPaymentTermDays int    `json:"net_payment_term_days"`
	Memo               string `json:"memo,omitempty"`
	// Footer is the tenant's invoice footer as it was when this invoice was
	// issued, copied by the issue stamp (ADR-109). Empty on a draft, and on
	// an invoice issued with no footer set or before footers were copied.
	Footer    string    `json:"footer,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// BillingReason classifies the trigger that produced this invoice. It is
	// stamped at creation and never changed.
	BillingReason InvoiceBillingReason `json:"billing_reason,omitempty"`
	// CustomerStarted is true for a top-up the customer started from their
	// cost link. Stamped at creation and never changed. The scheduler
	// withdraws one left unpaid (CustomerTopupAbandonAfter).
	CustomerStarted bool `json:"customer_started"`
}

// CustomerTopupAbandonAfter is how long a top-up the customer started waits
// for its payment. The first hourly billing run after it withdraws the
// top-up, unless a payment may be under way on it
// (invoice.Service.WithdrawAbandonedTopups).
const CustomerTopupAbandonAfter = 2 * time.Hour

// InvoiceLineItemType is what a line bills: usage, an add-on, or a base fee.
// The engine writes no base-fee line now: earlier releases' invoices carry
// them, and an operator may add one to a one-off invoice.
type InvoiceLineItemType string

const (
	LineTypeBaseFee InvoiceLineItemType = "base_fee"
	LineTypeUsage   InvoiceLineItemType = "usage"
	LineTypeAddOn   InvoiceLineItemType = "add_on"
)

// InvoiceTaxUpdate is what UpdateTaxAtomic writes to a draft when Finalize
// works its tax out: the new tax decision and the headline totals. Each
// line's amount and tax stamps travel in the lineItems argument.
//
// An empty TaxCalculationID with TaxStatus=pending means the calculation
// failed. The draft stays a draft, the finalize is refused, and the notice
// shows the new error code.
type InvoiceTaxUpdate struct {
	// SubtotalCents and DiscountCents carry the net values read off the tax
	// application. In tax-inclusive mode the provider carves tax out of the
	// gross, so these are smaller than the gross the operator entered.
	// Storing them keeps subtotal − discount + tax == gross. In exclusive
	// mode they equal the stored header values, and the write changes
	// nothing.
	SubtotalCents int64
	DiscountCents int64
	// TaxFacts is the shared 13-field calculation bundle (see tax_facts.go).
	TaxFacts
	TotalAmountCents int64
	// BasisSubtotalCents and BasisDiscountCents are the invoice header the
	// computation started from. UpdateTaxAtomic refuses the write when,
	// under its lock, the header no longer holds them or the invoice's lines
	// are not the ones taxed. Otherwise a line added during the computation
	// would be left out of the total the write replaces (#1298).
	BasisSubtotalCents int64
	BasisDiscountCents int64
}

// InvoiceLineItem is one line of an invoice: what it bills, its quantity
// and price, its amount and its tax.
type InvoiceLineItem struct {
	ID        string              `json:"id"`
	InvoiceID string              `json:"invoice_id"`
	TenantID  string              `json:"tenant_id,omitempty"`
	LineType  InvoiceLineItemType `json:"line_type"`
	MeterID   string              `json:"meter_id,omitempty"`
	// MeterUnit is the meter's unit ("tokens", "seconds", …), stamped on
	// usage lines at write time. Invoice renderers use it to apply the
	// pricing display-scale convention (token rates are quoted per 1M, see
	// MeterUnitDisplayScale). A join would re-label old documents when a
	// meter is edited, so the unit is stamped. It is empty on non-usage
	// lines, and on lines written before migration 0173's backfill ran.
	MeterUnit   string `json:"meter_unit,omitempty"`
	Description string `json:"description"`
	// Quantity and QuantityDecimal are the two stored quantity columns. The
	// integer is the decimal truncated. QuantityDecimal is the exact
	// (possibly fractional) usage quantity. It is zero on lines that store
	// none (base-fee, proration and manual lines), which then use Quantity.
	// Neither is on the wire: MarshalJSON sends the one exact value,
	// ExactQuantity, as `quantity` (#1374).
	Quantity        int64           `json:"-"`
	QuantityDecimal decimal.Decimal `json:"-"`
	// UnitAmountCents is the stored whole-cent unit price. It is not on the
	// wire, because a sub-cent rate collapses to 0 in it. The line sends
	// DisplayUnitAmountDecimal as `unit_amount_decimal` instead (#1374).
	UnitAmountCents int64   `json:"-"`
	AmountCents     int64   `json:"amount_cents"`
	TaxRate         float64 `json:"tax_rate"` // Percent rate (4-decimal precision). ADR-042/043.
	TaxAmountCents  int64   `json:"tax_amount_cents"`
	TaxJurisdiction string  `json:"tax_jurisdiction,omitempty"`
	TaxCode         string  `json:"tax_code,omitempty"`
	// TaxabilityReason carries Stripe's structured reason (for example
	// "standard_rated", "reverse_charge", "not_collecting",
	// "customer_exempt", "product_exempt", "zero_rated"), or one of
	// Hardcount's own: TaxReasonPaidFromCredit on a usage line, and, on a
	// top-up line stored before tax moved to the top-up,
	// TaxReasonPrepaidCreditPurchase. The dashboard shows a badge for
	// non-trivial values, and the PDF adds a legend when a line is
	// customer-exempt, product-exempt, paid from credit or an untaxed credit
	// purchase. Otherwise it is empty for non-Stripe providers.
	TaxabilityReason string `json:"tax_reason,omitempty"`
	TotalAmountCents int64  `json:"total_amount_cents"`
	Currency         string `json:"currency"`
	PricingMode      string `json:"pricing_mode,omitempty"`
	// PriceID is the plan price that billed a usage line, and DimensionMatch
	// the events that price takes (ADR-130 §16). Empty on other lines.
	PriceID        string            `json:"price_id,omitempty"`
	DimensionMatch map[string]string `json:"dimension_match,omitempty"`
	// NominalUnitAmountDecimal is the configured per-unit rate that was
	// billed (decimal cents) on per_unit usage lines. It is the clean
	// rate-card figure (0.0003 = $0.000003/token). effectiveUnitAmountDecimal
	// (amount÷quantity) differs by the cent rounding of the line total: 6,000
	// tokens billed 2¢ give an effective 0.00033¢ and a nominal 0.0003¢.
	//
	// It is stamped at build from the price version the line was rated at,
	// not derived on read. An edit keeps the price ID, so re-reading the
	// price gives its latest rate, not the rate billed (ADR-054).
	//
	// It is nil on every line with no single configured rate, and those
	// lines fall back to the effective rate:
	//   - base_fee and proration lines, where the effective rate is the true
	//     figure;
	//   - graduated and package usage billed before migration 00277, which
	//     is blended, with no single rate;
	//   - add_on, discount and tax lines, whose whole-cent unit already
	//     equals the nominal rate.
	//
	// It is internal (json:"-"). The wire's unit_amount_decimal already
	// carries the display value through DisplayUnitAmountDecimal, so sending
	// this too would duplicate it on per_unit lines.
	NominalUnitAmountDecimal *decimal.Decimal `json:"-"`
	BillingPeriodStart       *time.Time       `json:"billing_period_start,omitempty"`
	BillingPeriodEnd         *time.Time       `json:"billing_period_end,omitempty"`
	Metadata                 map[string]any   `json:"metadata,omitempty"`
	CreatedAt                time.Time        `json:"created_at"`

	// CommitGrantedCents marks this line as a prepaid-commit purchase
	// (ADR-078). When the top-up is paid, the customer is granted a
	// credit block of this many cents (grant_kind='commit'). It may differ
	// from AmountCents, because a discounted commit sells $10k of credits
	// for $9k. It is valid only on an add_on line of a top-up invoice, alone
	// on it. buildLineItem and the store enforce that, and a CHECK
	// constraint backs the line rule up. Nil means not a commit line.
	CommitGrantedCents *int64 `json:"commit_granted_cents,omitempty"`
	// CreditValidDays is how many days the credit a commit line buys stays
	// usable after the payment, copied from the tenant's
	// topup_credit_valid_days when the top-up is created. Nil: it never
	// expires. A number of days, not an instant, so a late payment still
	// gets the whole period.
	CreditValidDays *int `json:"credit_valid_days,omitempty"`
}

// IsCommitLine reports whether this line funds a prepaid-commit grant.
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

// TaxReasonPrepaidCreditPurchase is the tax_reason on a top-up line stored
// while buying credit was untaxed and the usage it paid for was taxed
// (ADR-078's 2026-10-19 amendment). Nothing writes it now; those lines keep
// it, so their documents still explain the missing tax.
const TaxReasonPrepaidCreditPurchase = "prepaid_credit_purchase"

// TaxReasonPaidFromCredit is the tax_reason on a usage line: it carries no
// tax because the credit that pays it was taxed when it was bought (ADR-078's
// 2026-12-09 amendment). The PDF prints a legend that says so.
const TaxReasonPaidFromCredit = "paid_from_prepaid_credit"

// TopupTax is a top-up's line priced by the tax provider before the top-up
// is stored: the line with its tax, the top-up's subtotal and tax facts, and
// the tax_calculations row the answer was written to (empty when none was),
// which the top-up's create links to it.
type TopupTax struct {
	Line          InvoiceLineItem
	SubtotalCents int64
	TaxFacts
	CalculationRecordID string
}

// effectiveUnitAmountDecimal is the per-unit price in decimal cents, derived
// from the line's amount and quantity (amount_cents / quantity). It is the
// full-precision unit price that reconciles with the rounded line amount
// (quantity × unit ≈ amount). Unlike the whole-cent UnitAmountCents, it
// does not collapse a sub-cent rate to 0: 1000 units billed $3.00 give
// 0.3¢/unit = $0.003, not $0.00. It is derived on read from the stored
// values and never stored itself, so it cannot drift from the amount. It is
// the effective rate on purpose, because that stays well defined for
// blended, tiered and multi-dimensional lines with no single nominal rate.
// Precision is capped at 12 decimal places, like Stripe's
// unit_amount_decimal. It returns 0 when the quantity is 0, where a
// per-unit price means nothing.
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

// EffectiveUnitAmountDecimalFor is the per-unit price in decimal cents,
// derived from an amount and a quantity (amount ÷ quantity). It is capped at
// 12 decimal places, like Stripe's unit_amount_decimal. It is the
// full-precision rate that reconciles with the rounded line amount, and it
// never collapses a sub-cent rate to 0. It is well defined for a line with
// no stamped rate: one built before the stamp, or priced graduated or
// package before migration 00277. It returns 0 when quantity ≤ 0. The
// invoice line and the usage Activity panel use it, so the effective rate is
// computed the same way on both.
func EffectiveUnitAmountDecimalFor(amountCents int64, quantity decimal.Decimal) decimal.Decimal {
	if quantity.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero
	}
	return decimal.NewFromInt(amountCents).DivRound(quantity, 12)
}

// DisplayUnitAmountDecimal is the per-unit price to show on invoices (decimal
// cents): the stamped nominal configured rate when present (per_unit usage
// lines), else the effective amount÷quantity rate. The dashboard wire form,
// the hosted DTO and the PDF all show this one value. So the rate is the
// same on every surface, and clean for sub-cent per_unit rates: $0.000003,
// not the effective $0.00000333333333 that the line's cent rounding gives
// (ADR-054). The field NominalUnitAmountDecimal says why the nominal rate is
// stamped, not derived on read.
func (li InvoiceLineItem) DisplayUnitAmountDecimal() decimal.Decimal {
	if li.NominalUnitAmountDecimal != nil {
		return *li.NominalUnitAmountDecimal
	}
	return li.effectiveUnitAmountDecimal()
}

// MarshalJSON gives the line one quantity and one unit price on the wire
// (#1374). `quantity` is ExactQuantity as a decimal string.
// `unit_amount_decimal` is the full-precision per-unit price in decimal
// cents from DisplayUnitAmountDecimal: the nominal configured rate on
// per_unit usage lines, else the effective amount÷quantity rate. So a
// sub-cent rate never collapses to "$0.00" (ADR-054). Both are computed on
// the fly.
func (li InvoiceLineItem) MarshalJSON() ([]byte, error) {
	type alias InvoiceLineItem
	return json.Marshal(struct {
		alias
		Quantity          string `json:"quantity"`
		UnitAmountDecimal string `json:"unit_amount_decimal"`
	}{alias(li), li.ExactQuantity().String(), li.DisplayUnitAmountDecimal().String()})
}
