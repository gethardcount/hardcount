package domain

// AuthenticationRequiredCode is Stripe's code when the bank wants the customer
// to confirm a payment, usually by 3-D Secure
// (https://docs.stripe.com/declines/codes). It comes as the decline code or as
// the error's own code; package payment reads both.
//
// The card works, and the customer confirms on the payment page. Another
// charge without them cannot work, so the same card is not charged again, as
// Stripe Billing does
// (https://docs.stripe.com/billing/revenue-recovery/smart-retries#non-retryable-decline-codes).
// The payment-failed email has the link and asks them to confirm.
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
	// bank asks for the confirmation.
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
