package domain

import (
	"sort"
)

// hardDeclineCodes are the decline codes after which Hardcount does not charge
// the same card again for the same invoice (ADR-126). They are the codes that
// Stripe Billing never retries
// (https://docs.stripe.com/billing/revenue-recovery/smart-retries#non-retryable-decline-codes).
// Card networks may bill a fee to a merchant who tries such a card again.
//
// Two codes of Stripe's list are left out:
//
//   - authentication_required: the customer must confirm the payment, and
//     needs no other card. It has its own text (IsAuthenticationRequired);
//   - highest_risk_level: Stripe itself blocked the charge
//     (https://docs.stripe.com/declines#blocked-payments). It is no decline
//     code, and Hardcount never gets it as one.
//
// Any other code, such as fraudulent or expired_card, may be charged again, as
// Stripe does.
//
// incorrect_number can come as the decline code or as the error's own code.
// payment.declineCodeOf reads both.
var hardDeclineCodes = map[string]bool{
	"incorrect_number":                 true,
	"lost_card":                        true,
	"pickup_card":                      true,
	"stolen_card":                      true,
	"revocation_of_authorization":      true,
	"revocation_of_all_authorizations": true,
	"transaction_not_allowed":          true,
}

// IsHardDecline reports whether a Stripe decline code means the bank refused
// the card for good, so retrying the same card cannot succeed.
func IsHardDecline(declineCode string) bool {
	return hardDeclineCodes[declineCode]
}

// HardDeclineCodes returns the codes IsHardDecline accepts, sorted. The
// stores pass it to SQL, so a read and the Go check use one list.
func HardDeclineCodes() []string {
	out := make([]string, 0, len(hardDeclineCodes))
	for c := range hardDeclineCodes {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
