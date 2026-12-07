package domain

// AuthenticationRequiredCode is Stripe's code for an off-session charge the
// customer's bank wants the customer to confirm, usually with 3-D Secure
// ("The card was declined because the transaction requires authentication",
// https://docs.stripe.com/declines/codes). Stripe sends it as the decline
// code, and as the error code itself
// (https://docs.stripe.com/error-codes). The payment package reads both.
//
// The card works: the customer confirms the payment on the hosted invoice
// page, where Stripe runs 3-D Secure. What cannot work is another charge
// without the customer. So Hardcount follows Stripe Billing, which lists the
// code among those it does not retry: "the scheduled retries continue but
// the payment only executes if you obtain a new payment method"
// (https://docs.stripe.com/billing/revenue-recovery/smart-retries#non-retryable-decline-codes).
// Stripe Billing then emails the customer a link to confirm the payment
// (https://docs.stripe.com/billing/revenue-recovery/customer-emails#payment-confirmation-notifications).
// Hardcount's payment-failed email carries the hosted invoice link with the
// same request.
const AuthenticationRequiredCode = "authentication_required"

// IsAuthenticationRequired reports whether a Stripe decline code says the
// bank wants the customer to confirm the payment.
func IsAuthenticationRequired(declineCode string) bool {
	return declineCode == AuthenticationRequiredCode
}

// DeclineAsk is what a failed card payment asks of the customer, and the copy
// their email uses for it.
type DeclineAsk string

const (
	// DeclineAskNone: an ordinary decline. Pay the invoice or update the
	// card.
	DeclineAskNone DeclineAsk = ""
	// DeclineAskNewCard: the bank refused the card for good (IsHardDecline).
	// Pay with a different card. Collect payment does not charge this one.
	DeclineAskNewCard DeclineAsk = "new_card"
	// DeclineAskConfirm: the bank wants the customer to confirm the payment
	// (IsAuthenticationRequired). Pay on the hosted invoice page, where the
	// bank asks for the confirmation. Collect payment does not charge this
	// card.
	DeclineAskConfirm DeclineAsk = "confirm"
)

// DeclineAskOf is the ask for a Stripe decline code.
func DeclineAskOf(declineCode string) DeclineAsk {
	switch {
	case IsHardDecline(declineCode):
		return DeclineAskNewCard
	case IsAuthenticationRequired(declineCode):
		return DeclineAskConfirm
	}
	return DeclineAskNone
}

// NeedsCustomerAction reports whether a decline code says that charging the
// same card again without the customer cannot succeed: a hard decline (a
// different card is needed) or a request that the customer confirm the
// payment.
func NeedsCustomerAction(declineCode string) bool {
	return DeclineAskOf(declineCode) != DeclineAskNone
}
