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
	// Message tells the operator why the action is refused and what to do
	// instead. Always say both.
	Message string `json:"message,omitempty"`
}

// PaymentBlocksAction reports whether the invoice's payment stops an
// operator's action, and what to tell them. Change the rule here, and in the
// dashboard's copy of the first test (paymentIsUnresolved in
// web-v2/src/lib/status.ts).
//
//   - No payment has an unknown result: nothing is stopped here. The caller's
//     own rules about paid, void or draft still apply.
//   - One has, on an unpaid top-up: every action is.
//   - One has, on any other invoice: every action but a void and an offline
//     payment is.
func PaymentBlocksAction(inv Invoice, action InvoiceAction) PaymentBlock {
	if !inv.PaymentInFlight() {
		return PaymentBlock{}
	}

	// An unpaid top-up is a draft that only its payment ends, so there is
	// nothing to do but wait for Stripe.
	if inv.UnpaidTopup() {
		return PaymentBlock{
			Blocked: true,
			Code:    "payment_in_flight",
			Message: "Hardcount is checking this top-up's charge with Stripe. Nothing else can be done to it until Stripe answers.",
		}
	}

	// Any other invoice can be voided or recorded as paid. The customer may
	// have paid another way, or Stripe can no longer be asked. Neither moves
	// money. If Stripe took the payment after all, it is reported to the
	// operator to refund. While a charge may still be on its way to Stripe,
	// PaymentBlocksActionHeld refuses both.
	if action == ActionVoid || action == ActionRecordOfflinePayment {
		return PaymentBlock{}
	}

	return PaymentBlock{
		Blocked: true,
		Code:    "payment_in_flight",
		Message: inFlightMessage(action),
	}
}

// PaymentBlocksActionHeld is PaymentBlocksAction with the charge hold as well,
// for a void and an offline payment (ADR-127). A live hold stops every action.
// An ended one stops none, because its charge takes no more money.
//
// The hold is needed because a charge takes it first and only later marks the
// invoice unknown (ADR-137). In between PaymentBlocksAction sees nothing. A
// void then would do no harm, but would make the charge fail.
//
// Read hold in the transaction that read inv, with the invoice locked
// (ChargeHoldStateTx). Never call this when recording a card payment: the
// charge that has the hold must be able to record its own success.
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
