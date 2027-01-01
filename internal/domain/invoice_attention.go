package domain

import "time"

// AttentionSeverity says how urgent a notice is: Critical, then Warning, then
// Info. The dashboard has a color for each.
type AttentionSeverity string

const (
	AttentionSeverityInfo     AttentionSeverity = "info"
	AttentionSeverityWarning  AttentionSeverity = "warning"
	AttentionSeverityCritical AttentionSeverity = "critical"
)

// AttentionReason says why an invoice needs the operator. It is part of the
// public API and the dashboard decides by it, so never give a code another
// meaning. Attention.Code has the exact cause, such as payment.card_declined.
//
// These codes are not sent, and must not be used again: finalization_failed,
// payment_action_required, payment_method_required, commit_exposure,
// tax_calculation_failed and tax_location_required (ADR-009).
type AttentionReason string

const (
	// AttentionReasonPaymentFailed: the charge was declined. Attention.Code
	// has the cause.
	AttentionReasonPaymentFailed AttentionReason = "payment_failed"

	// AttentionReasonPaymentUnconfirmed: a charge was sent and its result is
	// not known yet. The reconciler asks Stripe, so the operator has nothing
	// to do.
	AttentionReasonPaymentUnconfirmed AttentionReason = "payment_unconfirmed"

	// AttentionReasonPaymentAnomaly: money came in that does not fit
	// (ADR-068). The customer paid twice, paid another amount, or paid a void
	// invoice. It is critical and is shown on paid and void invoices too,
	// because nothing is refunded unless the operator does it. Attention.Code
	// has the kind.
	AttentionReasonPaymentAnomaly AttentionReason = "payment_anomaly"

	// AttentionReasonPaymentProcessing: a payment may be in progress, though
	// the invoice names none yet. The customer has the payment page open or
	// just paid on it, or a charge holds the invoice. It ends by itself, so
	// the operator has nothing to do.
	AttentionReasonPaymentProcessing AttentionReason = "payment_processing"

	// AttentionReasonPaymentScheduled: the invoice is unpaid and there is a
	// card. The next billing run charges it, and Charge now does so at once.
	// Without a working Stripe key neither does, and the code says so.
	AttentionReasonPaymentScheduled AttentionReason = "payment_scheduled"

	// AttentionReasonTopupAwaitingPayment: a top-up nobody has paid yet,
	// with nothing charged (payment_status pending). Nothing collects it on
	// its own: the customer pays on its payment page, or the operator charges
	// a saved card or records a payment received another way. The notice
	// offers only what can work on this server and mode: no payment link
	// without Stripe or without the hosted page, and no email without SMTP.
	AttentionReasonTopupAwaitingPayment AttentionReason = "topup_awaiting_payment"

	// AttentionReasonNoPaymentMethod: the invoice is unpaid and the customer
	// has no card. It stays in the queue, and is charged as soon as a card is
	// added. Only the operator or the customer can add one.
	AttentionReasonNoPaymentMethod AttentionReason = "no_payment_method"

	// AttentionReasonDisputeLost: the customer disputed a payment with their
	// bank and won, so the bank took the money back. The invoice stays paid.
	// It is shown on paid invoices, where disputes are.
	AttentionReasonDisputeLost AttentionReason = "dispute_lost"

	// AttentionReasonDisputeOpen: the customer's bank holds a chargeback on a
	// top-up's own payment (an inquiry raises none), while the credit the
	// payment bought can still be spent. Critical; it clears when the
	// dispute closes, and a loss raises dispute_lost.
	AttentionReasonDisputeOpen AttentionReason = "dispute_open"

	// AttentionReasonRefundedInStripe: someone refunded this invoice's payment
	// in Stripe, and Hardcount did not record it as a credit note (ADR-134).
	// StripeRefundReviewReason says why not. Until the operator records the
	// refund or dismisses it, the invoice does not show that anything was
	// refunded. A refund that was recorded raises no notice.
	AttentionReasonRefundedInStripe AttentionReason = "refunded_in_stripe"

	// AttentionReasonPaidFromCredit: a usage invoice that the customer's
	// credit does not cover yet (PaidFromCreditOnly). No card is charged for
	// it. Each billing run applies their credit, so their next purchase of
	// credit pays it. The operator can void it. Money the customer sent is
	// recorded on a top-up, whose credit then pays this.
	AttentionReasonPaidFromCredit AttentionReason = PaidFromCreditCode
)

// AttentionAction is a next step for the operator. Each one has an API call or
// a dashboard page behind it.
type AttentionAction string

const (
	AttentionActionRetryPayment AttentionAction = "retry_payment"
	// AttentionActionReconcilePayment opens the payment in Stripe's dashboard,
	// to refund or correct it there. It is offered when money came in that
	// does not fit (ADR-068).
	AttentionActionReconcilePayment AttentionAction = "reconcile_payment"
	// AttentionActionChargeNow charges the invoice at once (Collect payment).
	AttentionActionChargeNow AttentionAction = "charge_now"
	// AttentionActionEmailPaymentLink emails the customer the invoice's payment
	// link (POST /v1/invoices/{id}/send). Offered on an unpaid top-up, and when
	// the bank asks the customer to confirm a payment.
	AttentionActionEmailPaymentLink AttentionAction = "email_payment_link"
	// AttentionActionAddPaymentMethod opens the customer's page, to add a card
	// when there is none.
	AttentionActionAddPaymentMethod AttentionAction = "add_payment_method"
	// AttentionActionUpdatePaymentMethod opens the dialog that sends the
	// customer a link to replace a declined card. The customer enters the new
	// card themselves, on Stripe's page.
	AttentionActionUpdatePaymentMethod AttentionAction = "update_payment_method"
	// AttentionActionConnectStripe opens Settings → Payments, to connect Stripe
	// or update a key Stripe refused. Offered on an invoice queued for the
	// automatic charge with no usable Stripe key.
	AttentionActionConnectStripe AttentionAction = "connect_stripe"
	// AttentionActionRecordStripeRefund records a refund made in Stripe that
	// Hardcount flagged as a credit note linked to it (POST /v1/credit-notes
	// with stripe_refund_id). Its TargetID is the refund's Stripe id.
	AttentionActionRecordStripeRefund AttentionAction = "record_stripe_refund"
	// AttentionActionCopyPaymentLink copies the invoice's payment page
	// address (the hosted invoice page, from its public token) for the
	// operator to send themselves.
	AttentionActionCopyPaymentLink AttentionAction = "copy_payment_link"
	// AttentionActionRecordPayment records a payment received outside
	// Hardcount (POST /v1/invoices/{id}/record-payment).
	AttentionActionRecordPayment AttentionAction = "record_payment"
)

// AttentionActionItem is one button of a notice. The first one is the main
// one. Label is the text to show, and a caller may use its own.
type AttentionActionItem struct {
	Code  AttentionAction `json:"code"`
	Label string          `json:"label,omitempty"`
	// TargetID names what the action acts on when the invoice alone does
	// not: a dispute's id, a refund's Stripe id.
	TargetID string `json:"target_id,omitempty"`
}

// Attention says what an invoice needs from the operator.
// classifyInvoiceAttention in package invoice works it out on each read from
// the invoice's own fields; it is not stored. An invoice that needs nothing
// has none, and the API then leaves the field out.
type Attention struct {
	Severity AttentionSeverity `json:"severity"`
	Reason   AttentionReason   `json:"reason"`
	// Message is what the operator reads first: one plain sentence of 25 words
	// or fewer, with what happens and what to do. Up to two more lines may
	// follow after "\n", for facts that must be seen at once. Everything
	// longer goes in Detail.
	Message string                `json:"message"`
	Actions []AttentionActionItem `json:"actions,omitempty"`

	// Code is the exact cause for programs, such as payment.declined. New ones
	// may be added at any time.
	Code string `json:"code,omitempty"`

	// Detail is the longer explanation: why this is so, what Hardcount does by
	// itself, and IDs that support may ask for. The dashboard shows it folded,
	// so never put something the operator must act on only here. What a
	// provider said goes in ProviderResponse. It may be empty.
	Detail string `json:"detail,omitempty"`

	// ProviderResponse is what another service said, such as Stripe's error
	// for a payment. Set it only from a real answer: the dashboard shows it as
	// "Provider response", so the operator knows that these are not
	// Hardcount's words.
	ProviderResponse string `json:"provider_response,omitempty"`

	// Since is when this began, as near as is known. For a failed or unknown
	// payment it is the invoice's updated_at.
	Since *time.Time `json:"since,omitempty"`

	// DueBy is when the invoice is due, for "Due by Jun 16". Hardcount does
	// nothing on that date. Nil when the invoice has none.
	DueBy *time.Time `json:"due_by,omitempty"`
}
