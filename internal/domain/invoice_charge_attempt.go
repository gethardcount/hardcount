package domain

import "time"

// ChargeAttemptOutcome is what became of one charge attempt. Only 'succeeded'
// and 'below_minimum' are final. A failed one can still succeed: on a payment
// page the customer may try again with the same payment.
type ChargeAttemptOutcome string

const (
	ChargeAttemptPending   ChargeAttemptOutcome = "pending"
	ChargeAttemptUnknown   ChargeAttemptOutcome = "unknown"
	ChargeAttemptFailed    ChargeAttemptOutcome = "failed"
	ChargeAttemptSucceeded ChargeAttemptOutcome = "succeeded"
	// ChargeAttemptBelowMinimum: the amount was below the least Stripe
	// charges. Only older releases wrote it; such a charge is 'failed' now.
	ChargeAttemptBelowMinimum ChargeAttemptOutcome = "below_minimum"
)

// AttemptReasonNeverConfirmed is the reason saved on an attempt whose payment
// was made at Stripe, never confirmed, and canceled there (ADR-137).
const AttemptReasonNeverConfirmed = "The charge was canceled at Stripe before it was confirmed; nothing was charged."

// ChargeAttemptTrigger names the writer that made the attempt.
type ChargeAttemptTrigger string

const (
	// ChargeTriggerAutoCharge: Hardcount charged the saved card by itself,
	// when a period closed, at finalize or in a billing run. The actor can
	// still be a person, when their finalize led to it.
	ChargeTriggerAutoCharge ChargeAttemptTrigger = "auto_charge"
	// ChargeTriggerChargeNow: someone asked for the charge, by "Charge now" or
	// POST /v1/invoices/{id}/collect. The attempt's actor says who.
	ChargeTriggerChargeNow ChargeAttemptTrigger = "charge_now"
	// ChargeTriggerDunningRetry: an automatic payment retry. Only releases
	// before migration 00278 wrote it; the invoice history still shows the
	// attempts it made.
	ChargeTriggerDunningRetry ChargeAttemptTrigger = "dunning_retry"
	// ChargeTriggerExternal: Stripe reported the attempt, paid or declined,
	// and none of Hardcount's own charges has it. So it was made on a payment
	// page.
	ChargeTriggerExternal ChargeAttemptTrigger = "external"
)

// InvoiceChargeAttempt is one attempt to charge an invoice (ADR-102). It is
// written when the payment is made at Stripe, and updated when its result is
// known, so the timeline shows each attempt once.
type InvoiceChargeAttempt struct {
	ID                    string
	TenantID              string
	InvoiceID             string
	StripePaymentIntentID string // empty when the PI create itself failed
	Trigger               ChargeAttemptTrigger
	Outcome               ChargeAttemptOutcome
	ProviderReason        string
	// DeclineCode is Stripe's decline_code for a declined attempt (empty
	// otherwise, and on rows written before migration 181).
	DeclineCode string
	// StripePaymentMethodID is the card the attempt charged. With
	// DeclineCode it tells Collect whether the card it is about to charge
	// was refused for good on this invoice (IsHardDecline), or whether the
	// bank asked the customer to confirm its last charge
	// (IsAuthenticationRequired).
	StripePaymentMethodID string
	AmountCents           int64
	OccurredAt            time.Time // real time the row was written
	EffectiveAt           time.Time // the instant of the attempt's action; the store stamps it from ctx
	Livemode              bool
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// PaymentFailureReport says that a payment failed. It comes from the charge
// itself, the webhook or the reconciler.
//
// The invoice shows one attempt: the one it waits on. Only a report about that
// one changes the invoice. Every report is saved on its own attempt, so the
// others can be seen too.
type PaymentFailureReport struct {
	PaymentIntentID string
	Message         string
	// DeclineCode and StripePaymentMethodID are the bank's reason and the card
	// it refused, or empty when the report does not know them. They are saved
	// on the attempt with the failure, and an empty one never replaces one
	// that is there.
	DeclineCode           string
	StripePaymentMethodID string
	// ChargedAtSeq is the charge counter the charge had. Only the charge
	// itself sets it, and its report then counts only if nothing else was
	// recorded meanwhile.
	ChargedAtSeq *int64
	// External is true for a payment on a payment page. Hardcount never waits
	// for one, so its failure is saved on its attempt and does not change the
	// invoice.
	External bool
}

// PaymentFailureResult says what a PaymentFailureReport did to the invoice.
type PaymentFailureResult struct {
	// Recorded: the invoice records this PaymentIntent's failure as its
	// current attempt, written by this report or by an earlier one. False
	// when the report was about another attempt, or the invoice is paid.
	Recorded bool
	// FirstNotice: this report is the one that sent payment.failed and the
	// customer's email. At most one report of a payment does.
	FirstNotice bool
}

// AttemptStanding says where a payment stands among the charges Hardcount
// itself made of the invoice. They run one at a time, because of the charge
// hold, so the order of their rows is the order they ran in.
type AttemptStanding int

const (
	// AttemptNotHardcount: no charge of Hardcount's has this payment. It was
	// made on a payment page, or the row was never saved.
	AttemptNotHardcount AttemptStanding = iota
	// AttemptNewest: the newest Hardcount-made attempt on the invoice.
	AttemptNewest
	// AttemptSuperseded: Hardcount has made a newer attempt since.
	AttemptSuperseded
)

// MovesInvoice reports whether this report changes the invoice. The store
// calls it under the row lock:
//
//   - The invoice is paid: no.
//   - It is a usage invoice that waits for credit: no. No card is charged for
//     one, so this is a late report from before that rule. Marked failed, it
//     would stay in a queue where no credit pays it.
//   - The invoice has this payment: yes, whoever made it.
//   - It is External: no, because Hardcount does not wait for it.
//   - It comes from the charge itself: only if the charge counter has not
//     moved, so nothing was recorded meanwhile.
//   - It is about another payment than the invoice has: no while that one's
//     result is unknown. Otherwise yes if it is Hardcount's newest attempt,
//     and no if there is a newer one. If Hardcount has no row of it, only when
//     the invoice has no payment at all.
func (r PaymentFailureReport) MovesInvoice(status InvoiceStatus, paymentStatus InvoicePaymentStatus, paidFromCredit bool, holdsPI string, seq int64, standing AttemptStanding) bool {
	switch {
	case status == InvoicePaid || paymentStatus == PaymentSucceeded:
		return false
	case paidFromCredit && paymentStatus == PaymentPending:
		return false
	case holdsPI != "" && holdsPI == r.PaymentIntentID:
		return true
	case r.External:
		return false
	case r.ChargedAtSeq != nil:
		return seq == *r.ChargedAtSeq
	case holdsPI != "" && paymentStatus == PaymentUnknown:
		return false
	case standing == AttemptNewest:
		return true
	case standing == AttemptSuperseded:
		return false
	default:
		return holdsPI == ""
	}
}
