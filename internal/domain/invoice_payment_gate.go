package domain

// InvoiceAction names an operator action whose availability depends on the
// invoice's payment state.
type InvoiceAction string

const (
	ActionVoid                 InvoiceAction = "void"
	ActionRecordOfflinePayment InvoiceAction = "record_offline_payment"
	ActionCollectPayment       InvoiceAction = "collect_payment"
	ActionEmailInvoice         InvoiceAction = "email_invoice"
)

// PaymentBlock is the answer to "does this invoice's payment state block this
// action, and what should the operator be told?"
type PaymentBlock struct {
	Blocked bool `json:"blocked"`
	// Code is machine-readable, for API consumers and the dashboard.
	Code string `json:"code,omitempty"`
	// Message is for the operator, and it must always answer both halves:
	// why the action is refused, and what to do instead. A refusal that names
	// no alternative leaves the operator stuck with an invoice and no next
	// step.
	Message string `json:"message,omitempty"`
}

// PaymentBlocksAction reports whether the invoice's payment state blocks an
// operator action, and what to tell the operator. It is the one statement of
// this rule: change it here, not at the call sites. The dashboard has one
// copy of the in-flight test, paymentIsUnresolved in
// web-v2/src/lib/status.ts.
//
// There are three cases:
//   - No payment in flight: nothing is blocked here. The caller's own status
//     rules (paid, voided, draft) still apply. They stay out of this function
//     on purpose, because they differ per action.
//   - In flight on an unpaid top-up: every action is refused until Stripe
//     answers.
//   - In flight on any other invoice: the charge is resolving on the
//     PaymentIntent the invoice names, so every action but void and offline
//     payment is refused and the operator is told to wait.
func PaymentBlocksAction(inv Invoice, action InvoiceAction) PaymentBlock {
	if !inv.PaymentInFlight() {
		return PaymentBlock{}
	}

	// An unpaid top-up is a draft whose only exit is its payment: while its
	// charge is in flight there is nothing an operator can do but wait for
	// Stripe.
	if inv.UnpaidTopup() {
		return PaymentBlock{
			Blocked: true,
			Code:    "payment_in_flight",
			Message: "Hardcount is checking this top-up's charge with Stripe. Nothing else can be done to it until Stripe answers.",
		}
	}

	// Any other invoice can be voided or paid offline: the exits for a customer
	// who paid another way, and for a charge Stripe cannot be asked about (the
	// key revoked, the PaymentIntent gone from the account). Neither moves
	// money. A payment Stripe took after all is flagged for a refund, as
	// payment.received_on_voided_invoice or payment.duplicate_charge, and does
	// not settle the invoice. While a charge request may still reach Stripe,
	// PaymentBlocksActionHeld refuses both by its live-hold rule.
	if action == ActionVoid || action == ActionRecordOfflinePayment {
		return PaymentBlock{}
	}

	return PaymentBlock{
		Blocked: true,
		Code:    "payment_in_flight",
		Message: inFlightMessage(action),
	}
}

// PaymentBlocksActionHeld is PaymentBlocksAction plus the charge hold, for
// the two actions that settle what is owed: void and offline payment
// (ADR-127). A charge sets the hold on the invoice while it works
// (charge_hold.go). hold is read in the same transaction as inv with the
// invoice row locked (ChargeHoldStateTx). On any other copy it answers a question
// about the past. The card settlement path must never call this, because the
// charge that holds the hold must be able to record its own success.
//
// The hold counts as in flight because a charge claim writes only the hold.
// payment_status stays 'pending' or 'failed' until the charge has created its
// PaymentIntent and put it on the invoice as 'unknown' (ADR-137), so until
// then PaymentBlocksAction alone sees nothing. A void or an offline payment
// that landed in that gap would make the charge's stamp fail, and nothing
// would be confirmed; refusing them here spares the charge.
//
// A live hold refuses every action, whatever the payment status. An ended
// hold refuses nothing: its attempt confirms nothing more (ADR-127,
// amendment 2026-12-15).
func PaymentBlocksActionHeld(inv Invoice, action InvoiceAction, hold ChargeHoldState) PaymentBlock {
	if b := PaymentBlocksAction(inv, action); b.Blocked {
		return b
	}
	if hold == ChargeHoldLive {
		return PaymentBlock{Blocked: true, Code: "payment_in_flight", Message: ChargeHoldRefusalMessage}
	}
	return PaymentBlock{}
}

// ChargeHoldRefusalMessage is what an operator reads when an action is refused
// because a charge holds the invoice. The hold ends on its own within five
// minutes of the charge's start (ChargeHoldTTL).
const ChargeHoldRefusalMessage = "A charge on this invoice is being confirmed with Stripe. Try again in a few minutes."

// inFlightMessage says why the action is refused while a charge resolves,
// and that waiting for its outcome is the next step.
func inFlightMessage(action InvoiceAction) string {
	const why = "a charge on this invoice is still being confirmed by the payment provider"
	switch action {
	case ActionCollectPayment:
		return why + " — retry once it resolves"
	case ActionEmailInvoice:
		return why + " — wait for it to report an outcome before asking the customer to pay again"
	default:
		return why + " — wait for it to report an outcome"
	}
}
