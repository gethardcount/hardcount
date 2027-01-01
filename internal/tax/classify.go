package tax

import (
	"errors"
	"regexp"
	"strings"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/errs"
)

// ErrorCode is the kind of a tax provider's failure. The API answers it as the
// error code "tax_" plus this value (billing's taxRefusal).
type ErrorCode string

const (
	// ErrCodeCustomerDataInvalid: the customer's billing profile lacks
	// something the provider needs, or has it wrong, such as no postal code in
	// the US. The operator fixes the profile and finalizes again.
	ErrCodeCustomerDataInvalid ErrorCode = "customer_data_invalid"

	// ErrCodeJurisdictionUnsupported: the provider cannot work out tax where
	// the customer is, often because the seller is not registered there. The
	// operator registers with the provider, or uses a manual rate.
	ErrCodeJurisdictionUnsupported ErrorCode = "jurisdiction_unsupported"

	// ErrCodeProviderOutage: a timeout, a refused connection or an HTTP 5xx.
	// The operator finalizes again later.
	ErrCodeProviderOutage ErrorCode = "provider_outage"

	// ErrCodeProviderAuth: the Stripe key is wrong, revoked or lacks the
	// permission. The operator replaces it in Settings.
	ErrCodeProviderAuth ErrorCode = "provider_auth"

	// ErrCodeProviderNotConfigured: Stripe Tax is chosen, and Stripe was never
	// connected for this mode. So there is no key to replace, unlike
	// ErrCodeProviderAuth. The operator connects Stripe for the mode, or
	// chooses another tax provider, which is one setting for both modes.
	ErrCodeProviderNotConfigured ErrorCode = "provider_not_configured"

	// ErrCodeUnknown: none of the above fits. The answer has the provider's
	// own message. A guess could send the operator to fix the wrong thing.
	ErrCodeUnknown ErrorCode = "unknown"
)

// FailureText returns why a provider's call failed, for the operator: Stripe's
// own message when it answered, else the error's text without the provider's
// name. At most 500 bytes.
func FailureText(err error) string {
	var se *stripe.Error
	if errors.As(err, &se) && se.Msg != "" {
		return errs.Clip(se.Msg, 500)
	}
	return errs.Clip(stripProviderPrefix(err.Error()), 500)
}

// Classify returns the kind of an error of Provider.Calculate. It looks for
// words in the error's text, because providers return a plain error. A Stripe
// error's text has its message, HTTP status, code and parameter
// (payment.safeStripeError).
//
// The first match wins, so the order of the checks matters. With no match it
// returns ErrCodeUnknown.
func Classify(err error) ErrorCode {
	if err == nil {
		return ""
	}
	msg := err.Error()
	low := strings.ToLower(msg)

	// Stripe was never connected for this mode. The text is Hardcount's own
	// (stripe.go). Keep this before the key check, because its text has
	// "credentials" in it too.
	if reNotConfigured.MatchString(low) {
		return ErrCodeProviderNotConfigured
	}
	// The key was refused.
	if reAuth.MatchString(low) {
		return ErrCodeProviderAuth
	}
	// The customer's details. Keep this before the outage check, so a 5xx
	// about a customer's details counts as this.
	if reCustomerData.MatchString(low) {
		return ErrCodeCustomerDataInvalid
	}
	// The seller is not registered there, or the provider does not cover it.
	if reJurisdiction.MatchString(low) {
		return ErrCodeJurisdictionUnsupported
	}
	// A timeout, a canceled call, a refused connection or an HTTP 5xx.
	if reOutage.MatchString(low) {
		return ErrCodeProviderOutage
	}
	return ErrCodeUnknown
}

var (
	reNotConfigured = regexp.MustCompile(
		`no client configured|no credentials configured|provider not connected|not configured for livemode|credentials connected for livemode|no .*credentials connected|no client for (mode|context)`,
	)
	reAuth = regexp.MustCompile(
		`invalid api key|expired api key|authentication required|unauthorized|invalid_api_key|api_key_invalid`,
	)
	reCustomerData = regexp.MustCompile(
		`postal[_ ]code|address|country|tax[_ ]?id|customer_details`,
	)
	reJurisdiction = regexp.MustCompile(
		`jurisdiction|registration|not registered|nexus|not supported|unsupported|tax_registration`,
	)
	// Match the status as "HTTP 503", not as bare digits: Stripe's request ID
	// is in the text and can hold them.
	reOutage = regexp.MustCompile(
		`timeout|timed out|connection refused|temporarily unavailable|service unavailable|http 5\d\d|gateway|context (canceled|deadline)`,
	)
)

// stripProviderPrefix removes the provider's name from the front of an error's
// text:
//
//	"stripe tax: no country" → "no country"
//	"stripe_tax: no country" → "no country"
//	"manual: rate not set"   → "rate not set"
func stripProviderPrefix(s string) string {
	for _, prefix := range []string{
		"stripe_tax:", "stripe tax:", "manual:", "none:",
	} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	return s
}
