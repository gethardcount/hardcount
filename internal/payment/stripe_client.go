package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// stripeErrorMessage extracts a clean human-readable message from Stripe SDK
// errors. All output is run through errs.Scrub so card last4, raw PANs, and
// emails can't leak into the invoice.last_payment_error column or slog
// fields downstream. Scrubbing at this single ingress point means every
// caller (persistence, logging, HTTP responses) is automatically safe.
func stripeErrorMessage(err error) string {
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) {
		if stripeErr.Msg != "" {
			return errs.Scrub(stripeErr.Msg)
		}
		return string(stripeErr.Code)
	}
	return errs.Scrub(err.Error())
}

// PaymentError categorises a failed PaymentIntent attempt. Unknown=true means
// the request's outcome could not be determined from the response (5xx, network
// drop, timeout) — callers must NOT treat this as a decline, because Stripe
// may have processed the charge server-side. A reconciler resolves these by
// querying Stripe after a cool-off window.
type PaymentError struct {
	Message         string
	DeclineCode     string // why the card was refused (insufficient_funds, lost_card, …): see declineCodeOf
	PaymentIntentID string // set when Stripe returned a PI object alongside the error
	Unknown         bool
	// CardMessage is Stripe's message when the error is a card error, the
	// one kind of message Stripe says can be shown to the customer
	// (cardErrorMessage); empty otherwise.
	CardMessage string
	// Card: Stripe answered card_error, so the customer's card refused the
	// charge, with a decline code or without. An invalid request is not one.
	Card bool
}

func (e *PaymentError) Error() string { return e.Message }

// ChargedNotSavedError is a charge that succeeded at Stripe and whose settle
// failed here. The invoice stays unknown on the PaymentIntent, so nothing
// charges it again; its webhook or the unknown sweep settles it.
type ChargedNotSavedError struct {
	PaymentIntentID string
	Cause           error // why the settle failed
}

func (e *ChargedNotSavedError) Error() string {
	return "charged by " + e.PaymentIntentID + ", but the settle failed: " + e.Cause.Error()
}

func (e *ChargedNotSavedError) Unwrap() error { return e.Cause }

// LogLevel is the level to log this error at:
//
//   - ERROR: an unknown outcome, or Stripe refused the request, not the card;
//   - INFO: the card was refused, with any decline code;
//   - WARN: the card was refused with none.
//
// A refused card is an ordinary outcome of collection, so it is not an ERROR.
func (e *PaymentError) LogLevel() slog.Level {
	switch {
	case e.Unknown || !e.Card:
		return slog.LevelError
	case e.DeclineCode != "":
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// OperatorSafeMessage is the sentence respond.FromError answers with
// (errs.SafeMessageError, ADR-026):
//
//   - a decline code: "Card was declined: " and the curated sentence for it
//     (decline_codes.go);
//   - a card error with none: Stripe's sentence for the card, which Stripe
//     writes to be shown to the cardholder, else "Card was declined.";
//   - anything else: a fixed sentence, so Stripe's text about the request
//     (idempotency conflicts, validation errors) never reaches the answer.
func (e *PaymentError) OperatorSafeMessage() string {
	if domain.IsAuthenticationRequired(e.DeclineCode) {
		// Not a decline: the card works once the customer confirms the
		// payment, which a charge made without them can't do.
		return customerMustConfirmMessage
	}
	if e.DeclineCode != "" {
		return "Card was declined: " + declineCodeToOperatorMessage(string(e.DeclineCode))
	}
	if e.Card {
		// A card error with no decline code, such as an expired card:
		// Stripe's own sentence says why, when it sent one.
		if e.CardMessage != "" {
			return e.CardMessage
		}
		return "Card was declined."
	}
	if e.Unknown {
		return "Stripe didn't confirm whether the charge went through. Hardcount will check with Stripe and update the invoice; don't charge again until it does."
	}
	return "Payment provider rejected the request. Please retry; if the problem persists, contact support."
}

// customerMustConfirmMessage is what Collect payment answers when Stripe
// returns authentication_required.
const customerMustConfirmMessage = "The customer's bank needs them to confirm this payment. Email them the payment link; they pay and confirm it on the hosted invoice page."

// OperatorErrorCode is the wire code that replaces the default one:
//
//   - payment_outcome_unknown when Stripe never answered, so a caller can
//     tell "the card may have been charged" from "Stripe refused" (nothing
//     was charged);
//   - authentication_required when the bank wants the customer to confirm
//     the payment, as Stripe names it, so a caller can send the customer
//     the payment page without reading the message;
//   - "" otherwise: card_declined for a card error, provider_error for the
//     rest (respond.FromError).
func (e *PaymentError) OperatorErrorCode() string {
	switch {
	case e.Unknown:
		return "payment_outcome_unknown"
	case e.Card && domain.IsAuthenticationRequired(e.DeclineCode):
		return domain.AuthenticationRequiredCode
	}
	return ""
}

// CardError reports whether Stripe answered with a card error: the card did
// not pay, because the bank declined it or wants the customer to confirm.
// respond.FromError answers it with a 402.
func (e *PaymentError) CardError() bool { return e.Card }

// humanizeDeclineCode turns a Stripe snake_case decline code into a phrase
// ("card_declined" → "Card declined"): underscores become spaces and the
// first letter is upper-cased. declineCodeToOperatorMessage falls back to it
// for a code not in the curated map.
func humanizeDeclineCode(code string) string {
	s := strings.ReplaceAll(code, "_", " ")
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ErrPaymentTransient means this charge request took no money and was not a
// decline. No caller marks the invoice failed for it: the automatic charge
// leaves the invoice for a later run, and Collect payment answers 503 (502
// for a refused key). errors.Is finds it in:
//   - notSentError: the charge stopped before its first request to Stripe
//     (the circuit breaker was open, the credentials could not be read, or
//     the re-check found the charge hold gone or unreadable);
//   - notConfirmedError: the charge stopped after a create that may have
//     reached Stripe, before the confirm;
//   - a 429 from Stripe;
//   - StripeKeyError: Stripe refused the key, or none is connected.
//
// At the confirm, a 429 comes back as an unknown outcome instead (a
// *PaymentError with Unknown set), and a refused key as a StripeKeyError
// with AtConfirm set. Either way the invoice stays 'unknown' on the
// PaymentIntent StampPendingConfirm stamped, and the Reconciler reads the
// outcome from Stripe.
//
// A 429 speaks only for the request it answers. When stripe-go resent a
// confirm after a network error, the first send under the same key may still
// be running at Stripe and charge the card (#976). The invoice already names
// the PaymentIntent, so the Reconciler reads what it did. A 429 to the
// create is harmless: at most an unconfirmed PaymentIntent exists.
var ErrPaymentTransient = errors.New("payment attempt skipped; upstream breaker open, timeout before Stripe, or Stripe rate limit")

// notSentError is a charge that stopped before its first request to Stripe.
// cause says in words what stopped it. err is the error behind that, or nil.
// errors.Is finds domain.ErrChargeNotConfirmed and ErrPaymentTransient in it,
// and anything err matches.
type notSentError struct {
	cause string
	err   error
}

func (e *notSentError) Error() string {
	if e.err != nil {
		return "charge not sent to Stripe: " + e.cause + ": " + e.err.Error()
	}
	return "charge not sent to Stripe: " + e.cause
}

func (e *notSentError) Is(target error) bool {
	return target == domain.ErrChargeNotConfirmed || target == ErrPaymentTransient //nolint:errorlint // Is compares the sentinels themselves
}

func (e *notSentError) Unwrap() error { return e.err }

// notConfirmedError is a charge that stopped before its confirm, at a point
// where its create may have reached Stripe. It keeps err's text and what err
// matches, and errors.Is also finds domain.ErrChargeNotConfirmed and
// ErrPaymentTransient in it.
type notConfirmedError struct{ err error }

func (e *notConfirmedError) Error() string { return e.err.Error() }

func (e *notConfirmedError) Unwrap() error { return e.err }

func (e *notConfirmedError) Is(target error) bool {
	return target == domain.ErrChargeNotConfirmed || target == ErrPaymentTransient //nolint:errorlint // Is compares the sentinels themselves
}

// ErrStripeCredentialsUnavailable is the ErrPaymentTransient for a request
// that never left: the tenant's Stripe credentials could not be read (a
// database blip). Unlike a 429 it says nothing could be running at Stripe, so
// the charge releases its hold (ADR-127).
var ErrStripeCredentialsUnavailable error = &notSentError{cause: "Stripe credentials could not be read"}

// StripeKeyError is a charge that never ran because Stripe refused the
// tenant's API key (401: the key is invalid or was rolled; 403: a restricted
// key without permission to create PaymentIntents) or because no key is
// connected for this mode. The key is wrong, not the card, so it is not a
// decline: the invoice is not marked failed, and
// no customer email carries Stripe's sentence. The operator is told instead
// (a metric, an ERROR line, and the Settings → Payments notice).
//
// It wraps ErrPaymentTransient so every charge caller skips the tick
// unchanged. It must not be or wrap a *PaymentError: the auto-charge sweep
// and Collect both check errors.As(*PaymentError) with
// Unknown=false before ErrPaymentTransient, and would count it as a decline.
// So ErrStripeNotConfigured is not wrapped either: it is itself a
// PaymentError, and refunds and the checkout sync check for it.
type StripeKeyError struct {
	Reason  string // StripeKeyRejected or StripeKeyNotConfigured
	Message string // Stripe's own sentence, scrubbed; empty for not_configured
	// AtConfirm: the key was refused at the confirm, after the invoice was
	// stamped unknown on its PaymentIntent. The invoice is not unchanged, and
	// collecting again is refused until the unknown sweep has read that
	// PaymentIntent, which needs a working key.
	AtConfirm bool
	// NotACharge: the key was refused on a call that charges nothing, such
	// as making the customer's Stripe customer or a card setup page, so the
	// answer says to try again rather than to collect again.
	NotACharge bool
}

// Reasons of a StripeKeyError; also the label of
// hardcount_stripe_key_unusable_total.
const (
	StripeKeyRejected      = "rejected"
	StripeKeyNotConfigured = "not_configured"
)

func (e *StripeKeyError) Error() string {
	if e.Reason == StripeKeyNotConfigured {
		return "payment attempt skipped: stripe not configured for this mode"
	}
	if e.NotACharge {
		return "stripe rejected the API key: " + e.Message
	}
	return "payment attempt skipped: stripe rejected the API key: " + e.Message
}

func (e *StripeKeyError) Unwrap() error { return ErrPaymentTransient }

// OperatorSafeMessage implements errs.SafeMessageError. Stripe's own
// sentence names the key's last characters or the missing permission; it
// goes to the log and the Settings notice, not to this response.
func (e *StripeKeyError) OperatorSafeMessage() string {
	if e.AtConfirm {
		return "Stripe refused this account's API key while the payment was being confirmed, so its outcome is not known yet. Update the key under Settings → Payments. Hardcount then reads the payment from Stripe and records the result; collecting again is refused until it has."
	}
	if e.NotACharge {
		return "Stripe refused this account's API key. Update the key under Settings → Payments, then try again."
	}
	return "Stripe refused this account's API key (or none is connected for this mode). Nothing was charged. Update the key under Settings → Payments, then collect again."
}

// OperatorErrorCode names the fault so a caller can tell it from a decline.
func (e *StripeKeyError) OperatorErrorCode() string { return "stripe_key_unusable" }

// KeyRefusal is Stripe refusing the key itself (401, or 403 for a restricted
// key without the permission) as a StripeKeyError, or nil for any other error.
func KeyRefusal(err error) *StripeKeyError {
	var se *stripe.Error
	if errors.As(err, &se) && (se.HTTPStatusCode == http.StatusUnauthorized || se.HTTPStatusCode == http.StatusForbidden) {
		return &StripeKeyError{Reason: StripeKeyRejected, Message: errs.Scrub(se.Msg)}
	}
	return nil
}

// BelowMinimumError is Stripe refusing a charge, or a payment-mode Checkout
// Session, because the amount is below Stripe's minimum charge: HTTP 400,
// invalid_request_error, code amount_too_small (seen on a test-mode account,
// 2026-10-22: "Amount must be at least $0.50 usd"). Stripe makes no
// PaymentIntent and no session, so nothing was charged, and asking again
// gets the same answer with any card. domain.ErrBelowMinimumCharge says what
// Hardcount does with it.
//
// It must not be or wrap a *PaymentError, for the reason StripeKeyError
// gives: the auto-charge sweep and Collect both read a
// *PaymentError with Unknown=false as a decline. Nor ErrPaymentTransient:
// that leaves the invoice queued, and the sweep would ask Stripe every tick.
type BelowMinimumError struct {
	Message string // Stripe's sentence, scrubbed; it names the minimum
}

func (e *BelowMinimumError) Error() string {
	return "below Stripe's minimum charge: " + e.Message
}

func (e *BelowMinimumError) Unwrap() error { return domain.ErrBelowMinimumCharge }

// belowMinimumOf reads Stripe's amount_too_small refusal off err, or nil.
// Keyed on the error code, not the message: the code is Stripe's contract.
func belowMinimumOf(err error) *BelowMinimumError {
	var se *stripe.Error
	if errors.As(err, &se) && se.Code == stripe.ErrorCodeAmountTooSmall {
		return &BelowMinimumError{Message: stripeErrorMessage(err)}
	}
	return nil
}

// BelowMinimumOf is belowMinimumOf for the hosted page's Checkout Session
// create, which calls stripe-go itself (api/adapters.go).
func BelowMinimumOf(err error) *BelowMinimumError { return belowMinimumOf(err) }

// IsDefiniteRefusal reports whether Stripe answered a create request with a
// refusal that proves it created nothing: a 4xx other than 409 (a request
// with the same idempotency key may still be running, #976) and 429 (it
// speaks only for this request), and not an idempotency_error (the key was
// used before, so an earlier request reached Stripe). A network error, a 5xx
// or anything that is not a Stripe error is not one.
func IsDefiniteRefusal(err error) bool {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return false
	}
	switch {
	case se.HTTPStatusCode < 400 || se.HTTPStatusCode >= 500:
		return false
	case se.HTTPStatusCode == http.StatusConflict || se.HTTPStatusCode == http.StatusTooManyRequests:
		return false
	case se.Type == stripe.ErrorTypeIdempotency:
		return false
	}
	return true
}

// isRateLimited reports whether Stripe refused the request with HTTP 429. A
// real test-mode reply (2026-10-14) is status 429, type "rate_limit_error",
// code "rate_limit", with no PaymentIntent. Stripe sends 429 only before it
// processes a request, so this request charged nothing. It says nothing about
// an earlier request under the same key: stripe-go resends after a network
// error, and a 429 to the resend can follow a first request that Stripe is
// still running (#976). A 429 lock_timeout is retried by stripe-go itself and
// reaches here only once its retries are spent.
func isRateLimited(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && se.HTTPStatusCode == http.StatusTooManyRequests
}

// declineCodeOf is the code that says why Stripe refused a card: the error's
// decline_code, or, on a card_error that has none, the error's code when that
// code needs the customer to act (domain.NeedsCustomerAction): a hard decline
// (domain.IsHardDecline, #966) or authentication_required. Stripe sends incorrect_number either
// way: as the bank's decline code under card_declined, or as its own error
// code with no decline code
// (https://docs.stripe.com/testing#declined-payments, "Incorrect number
// decline"). authentication_required is a decline code and an error code
// too (https://docs.stripe.com/declines/codes,
// https://docs.stripe.com/error-codes). Any other error code stays out, so
// that decline keeps Stripe's own message.
func declineCodeOf(errType, code, declineCode string) string {
	// error_on_requires_action fails a payment the bank wants confirmed with
	// code authentication_required and decline code
	// authentication_not_handled. It is the same ask of the customer as the
	// bank's own authentication_required decline, so it is read as that one.
	if errType == string(stripe.ErrorTypeCard) && code == domain.AuthenticationRequiredCode {
		return domain.AuthenticationRequiredCode
	}
	if declineCode != "" {
		return declineCode
	}
	if errType == string(stripe.ErrorTypeCard) && domain.NeedsCustomerAction(code) {
		return code
	}
	return ""
}

// cardErrorMessage is Stripe's message for a card error, scrubbed, and ""
// for any other error type. Stripe: "For card errors, these messages can be
// shown to your users" (https://docs.stripe.com/api/errors, message). The
// other types' messages are written for the developer ("This
// PaymentIntent's payment_method could not be updated"), so the customer's
// payment-failed email shows only this one (customerFailureReason).
func cardErrorMessage(errType, msg string) string {
	if errType != string(stripe.ErrorTypeCard) {
		return ""
	}
	return errs.Scrub(msg)
}

// classifyStripeError maps a stripe-go SDK error to a PaymentError. Non-Stripe
// errors (context cancel, DNS failure wrapped by our code, etc.) are treated
// as unknown, because we cannot prove the request never reached Stripe.
func classifyStripeError(err error) *PaymentError {
	if err == nil {
		return nil
	}
	var stripeErr *stripe.Error
	if !errors.As(err, &stripeErr) {
		return &PaymentError{Message: errs.Scrub(err.Error()), Unknown: true}
	}

	pe := &PaymentError{
		Message:     stripeErrorMessage(err),
		DeclineCode: declineCodeOf(string(stripeErr.Type), string(stripeErr.Code), string(stripeErr.DeclineCode)),
		CardMessage: cardErrorMessage(string(stripeErr.Type), stripeErr.Msg),
	}
	if stripeErr.PaymentIntent != nil {
		pe.PaymentIntentID = stripeErr.PaymentIntent.ID
	}

	// A 409 is never a definite failure, whatever its type (#976). Stripe
	// answers 409 while another request with the same idempotency key is still
	// running, and stripe-go retries a network error under the same key. So a
	// dropped connection on a request Stripe is still running comes back as
	// 409 "key in use", and the first request can still charge the card.
	// Read by its type (invalid_request_error), it marked the invoice failed,
	// and the next charge sends a new key: a second charge.
	// The other 409, "same key, different parameters" (idempotency_error),
	// was already unclear and is handled as before.
	if stripeErr.HTTPStatusCode == http.StatusConflict {
		pe.Unknown = true
		// Not a decline either, whatever its type: Stripe sends declines as
		// 402. A decline code here would land on the unknown attempt row,
		// where RetryBlockingDecline reads it and stops Collect from charging
		// the card (#966), and the API would say "Card was declined".
		pe.DeclineCode = ""
		return pe
	}

	switch stripeErr.Type {
	case stripe.ErrorTypeCard:
		// The card refused the charge; no charge occurred. (A 409 returned
		// above.)
		pe.Unknown, pe.Card = false, true
	case stripe.ErrorTypeInvalidRequest:
		// Stripe rejected the request itself; no charge occurred. (A 409
		// returned above.)
		pe.Unknown = false
	case stripe.ErrorTypeIdempotency:
		// AMBIGUOUS, not a rejection — and it used to be grouped with the two
		// above under "no charge occurred", which is backwards. Stripe raises
		// this when the key was ALREADY USED with different parameters, so the
		// one thing it proves is that an attempt with this key reached Stripe;
		// a PaymentIntent may well be live and charging right now.
		//
		// Classifying it as a definite failure stamped payment_status='failed',
		// told the customer their card had failed, and freed the next charge
		// to mint a SECOND PaymentIntent alongside the first. Unknown routes
		// it to the reconciler instead, which is the component whose entire
		// job is "an attempt may exist at Stripe — go
		// find out". Found 2026-07-30 auditing the idempotency-key seed (#678).
		//
		// The key is logged at the call site precisely for this case: Stripe's
		// dashboard is searchable by idempotency key, so an operator can find
		// the live PI even when the error carries no PI id.
		pe.Unknown = true
	case stripe.ErrorTypeAPI:
		// 5xx from Stripe — request may or may not have been processed.
		pe.Unknown = true
	default:
		// Unknown error type — fail safe, treat as ambiguous.
		pe.Unknown = true
	}
	return pe
}

// ErrStripeNotConfigured is returned when a call routes to a Stripe mode
// (live or test) for which the tenant has not connected credentials. It is a
// PaymentError, which the API answers 502 "Please retry", so a request route
// answers errs.StripeNotConnected() instead (409, "connect it under
// Settings").
var ErrStripeNotConfigured = &PaymentError{Message: "stripe not configured for this mode"}

// ErrNoSavedCard is FetchCardDetails' "the Stripe customer has no card" — a
// one-off payment where the customer did not save the card. It is the only
// FetchCardDetails error that means "nothing to record"; any other is a
// failed lookup and must be retried.
var ErrNoSavedCard = errors.New("no saved card on the Stripe customer")

// LiveStripeClient wraps the Stripe SDK for PaymentIntent operations. Despite
// the "Live" in the name, it handles both live and test modes: each call
// resolves the tenant and mode on ctx through StripeClients.ResolveCtx. A
// caller outside a request (a background job, a sweep) must set the tenant
// first with auth.WithTenantID, or the call fails and nothing reaches Stripe.
// Implements the StripeClient interface used by the payment adapter.
type LiveStripeClient struct {
	clients *StripeClients
}

// NewLiveStripeClient creates a client from the mode-aware StripeClients
// bundle. Returns nil if clients is nil or has no configured modes.
func NewLiveStripeClient(clients *StripeClients) *LiveStripeClient {
	if !clients.Has() {
		return nil
	}
	return &LiveStripeClient{clients: clients}
}

// client resolves the Stripe client for ctx: ErrStripeNotConfigured when the
// tenant has no credentials for this mode, ErrStripeCredentialsUnavailable
// (an ErrPaymentTransient: nothing was sent to Stripe; retry) when the
// credentials could not be read. A lookup blip used to read as "not
// configured" — a definite failure.
func (c *LiveStripeClient) client(ctx context.Context) (*stripe.Client, error) {
	// A nil receiver (a caller built without StripeClients) answers not
	// configured.
	if c == nil || c.clients == nil {
		return nil, ErrStripeNotConfigured
	}
	sc, err := c.clients.ResolveCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStripeCredentialsUnavailable, err)
	}
	if sc == nil {
		return nil, ErrStripeNotConfigured
	}
	return sc, nil
}

// CreateUnconfirmedPaymentIntent creates one charge attempt's PaymentIntent
// without confirming it, so no money can move (ADR-137). The caller puts its
// id on the invoice, then calls ConfirmPaymentIntent. The
// confirm-time settings (off_session, error_on_requires_action) go on the
// confirm: Stripe takes off_session only together with confirmation.
func (c *LiveStripeClient) CreateUnconfirmedPaymentIntent(ctx context.Context, params PaymentIntentParams) (PaymentIntentResult, error) {
	sc, err := c.client(ctx)
	if errors.Is(err, ErrStripeNotConfigured) {
		return PaymentIntentResult{}, &StripeKeyError{Reason: StripeKeyNotConfigured}
	}
	if err != nil {
		return PaymentIntentResult{}, err
	}
	if params.PaymentMethodID == "" {
		return PaymentIntentResult{}, &PaymentError{Message: "customer has no payment method on file"}
	}
	metadata := make(map[string]string, len(params.Metadata))
	for k, v := range params.Metadata {
		metadata[k] = v
	}
	pi, err := sc.V1PaymentIntents.Create(ctx, &stripe.PaymentIntentCreateParams{
		Amount:             stripe.Int64(params.AmountCents),
		Currency:           stripe.String(params.Currency),
		Customer:           stripe.String(params.CustomerID),
		PaymentMethod:      stripe.String(params.PaymentMethodID),
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		Params: stripe.Params{
			IdempotencyKey: stripe.String(SentIdempotencyKey(params.IdempotencyKey, params.PaymentMethodID)),
			Metadata:       metadata,
		},
		Description: stripe.String(params.Description),
	})
	if err != nil {
		return PaymentIntentResult{}, classifyPaymentIntentWriteError(err)
	}
	return PaymentIntentResult{ID: pi.ID, Status: string(pi.Status), ClientSecret: pi.ClientSecret}, nil
}

// ConfirmPaymentIntent confirms a PaymentIntent that CreateUnconfirmedPaymentIntent
// made: the step where money moves. The invoice names the PaymentIntent
// before this call (StampPendingConfirm), so after an unclear answer the
// Reconciler can always read it. A refusal's *PaymentError names the
// PaymentIntent only when it is a card error (below).
//
// A confirm Stripe refuses as payment_intent_unexpected_state is not a
// decline: an earlier confirm of the same PaymentIntent already moved it on
// (stripe-go resent after a lost reply, or a retry of this attempt). Read by
// its type (invalid_request_error) it would mark a paid invoice failed, so
// the PaymentIntent is read and its real state returned instead.
func (c *LiveStripeClient) ConfirmPaymentIntent(ctx context.Context, paymentIntentID string, params PaymentIntentParams) (PaymentIntentResult, error) {
	sc, err := c.client(ctx)
	if errors.Is(err, ErrStripeNotConfigured) {
		return PaymentIntentResult{}, &StripeKeyError{Reason: StripeKeyNotConfigured}
	}
	if err != nil {
		return PaymentIntentResult{}, err
	}
	pi, err := sc.V1PaymentIntents.Confirm(ctx, paymentIntentID, &stripe.PaymentIntentConfirmParams{
		PaymentMethod:         stripe.String(params.PaymentMethodID),
		OffSession:            stripe.Bool(true),
		ErrorOnRequiresAction: stripe.Bool(true),
		Params: stripe.Params{
			IdempotencyKey: stripe.String(SentIdempotencyKey(params.IdempotencyKey, params.PaymentMethodID) + "_confirm"),
		},
	})
	if err != nil {
		var se *stripe.Error
		if errors.As(err, &se) && string(se.Code) == "payment_intent_unexpected_state" {
			got, gerr := c.GetPaymentIntent(ctx, paymentIntentID)
			if gerr == nil && (got.Status == domain.ProviderPISucceeded || got.Status == domain.ProviderPIProcessing) {
				return got, nil
			}
			return PaymentIntentResult{}, &PaymentError{Message: stripeErrorMessage(err), PaymentIntentID: paymentIntentID, Unknown: true}
		}
		// A definite refusal names the PaymentIntent only when it is a card
		// error: a bank's answer about this payment. A request Stripe refused
		// outright (an invalid request) names none, whatever its error body
		// carries: Stripe puts the payment_intent object on errors of a
		// request that involves one, a refused confirm included. The caller
		// tells the two apart by this field: only a decline is reported as a
		// failed payment, with a customer email.
		werr := classifyPaymentIntentWriteError(err)
		var pe *PaymentError
		if errors.As(werr, &pe) && !pe.Unknown {
			if se != nil && se.Type == stripe.ErrorTypeCard {
				pe.PaymentIntentID = paymentIntentID
			} else {
				pe.PaymentIntentID = ""
			}
		}
		return PaymentIntentResult{}, werr
	}
	return PaymentIntentResult{ID: pi.ID, Status: string(pi.Status), ClientSecret: pi.ClientSecret}, nil
}

// classifyPaymentIntentWriteError maps a create or confirm error: a 429 is transient, a refused key is a key error,
// below Stripe's minimum is its own error, the rest by classifyStripeError.
func classifyPaymentIntentWriteError(err error) error {
	if isRateLimited(err) {
		return fmt.Errorf("%w: stripe rate limit: %v", ErrPaymentTransient, errs.Scrub(err.Error()))
	}
	if ke := KeyRefusal(err); ke != nil {
		return ke
	}
	if bm := belowMinimumOf(err); bm != nil {
		return bm
	}
	return classifyStripeError(err)
}

func (c *LiveStripeClient) FetchCardDetails(ctx context.Context, stripeCustomerID string) (CardDetails, error) {
	sc, err := c.client(ctx)
	if err != nil {
		return CardDetails{}, err
	}

	// Get the most recently created card
	var latest *stripe.PaymentMethod
	for pm, err := range sc.V1PaymentMethods.List(ctx, &stripe.PaymentMethodListParams{
		Customer: stripe.String(stripeCustomerID),
		Type:     stripe.String("card"),
	}) {
		if err != nil {
			// A failed page is not "no card" (and a partial list could pick
			// an older card as the newest): fail, the caller retries.
			return CardDetails{}, fmt.Errorf("list cards for customer %s: %w", stripeCustomerID, classifyStripeError(err))
		}
		if latest == nil || pm.Created > latest.Created {
			latest = pm
		}
	}
	if latest == nil || latest.Card == nil {
		return CardDetails{}, fmt.Errorf("customer %s: %w", stripeCustomerID, ErrNoSavedCard)
	}

	// Read only. This used to set the newest card as Stripe's default,
	// ignoring errors, which split Stripe's copy from Hardcount's default (the
	// card Hardcount charges). Stripe's default now follows Hardcount's, set by the
	// payment-methods service whenever Hardcount's default changes (ADR-053).
	return CardDetails{
		PaymentMethodID: latest.ID,
		Brand:           string(latest.Card.Brand),
		Last4:           latest.Card.Last4,
		ExpMonth:        int(latest.Card.ExpMonth),
		ExpYear:         int(latest.Card.ExpYear),
	}, nil
}

// FetchCardForPaymentIntent retrieves the card actually charged on
// a specific PaymentIntent. Unlike FetchCardDetails (which returns
// the newest card on the Stripe customer), this works for one-off Checkout
// payments where the customer didn't save the PM — Stripe still
// creates an ephemeral PaymentMethod object for the charge that
// stays accessible through the PI's `payment_method` field. ADR-020.
func (c *LiveStripeClient) FetchCardForPaymentIntent(ctx context.Context, paymentIntentID string) (CardDetails, error) {
	sc, err := c.client(ctx)
	if err != nil {
		return CardDetails{}, err
	}
	pi, err := sc.V1PaymentIntents.Retrieve(ctx, paymentIntentID, &stripe.PaymentIntentRetrieveParams{
		Expand: []*string{stripe.String("payment_method")},
	})
	if err != nil {
		return CardDetails{}, classifyStripeError(err)
	}
	if pi.PaymentMethod == nil || pi.PaymentMethod.Card == nil {
		// Non-card payment method (bank, wallet) or expansion
		// returned the bare ID — we don't render anything.
		return CardDetails{}, nil
	}
	// Prefer DisplayBrand: it accounts for dual-branded cards where
	// the customer chose which network to use (e.g. Cartes
	// Bancaires vs Visa on a French co-branded card). Fall back to
	// Brand when DisplayBrand isn't populated by older Stripe API
	// versions. Both fields are Stripe's lowercase enum form;
	// invoice.brandDisplayName handles the title-cased presentation.
	brand := pi.PaymentMethod.Card.DisplayBrand
	if brand == "" {
		brand = string(pi.PaymentMethod.Card.Brand)
	}
	return CardDetails{
		PaymentMethodID: pi.PaymentMethod.ID,
		Brand:           brand,
		Last4:           pi.PaymentMethod.Card.Last4,
		ExpMonth:        int(pi.PaymentMethod.Card.ExpMonth),
		ExpYear:         int(pi.PaymentMethod.Card.ExpYear),
	}, nil
}

func (c *LiveStripeClient) CancelPaymentIntent(ctx context.Context, paymentIntentID string) error {
	sc, err := c.client(ctx)
	if err != nil {
		return err
	}
	_, err = sc.V1PaymentIntents.Cancel(ctx, paymentIntentID, nil)
	if err != nil {
		return fmt.Errorf("stripe cancel: %s", stripeErrorMessage(err))
	}
	return nil
}

// GetPaymentIntent fetches the current state of a PaymentIntent. The unknown
// and processing sweeps read it: Stripe is the source of truth for what a
// charge did. A failed read (a refused key, a PaymentIntent not in this
// account, a 5xx, no answer) is an error the sweep reports and retries on a
// later tick; the invoice stays as it is.
func (c *LiveStripeClient) GetPaymentIntent(ctx context.Context, paymentIntentID string) (PaymentIntentResult, error) {
	sc, err := c.client(ctx)
	if err != nil {
		return PaymentIntentResult{}, err
	}
	pi, err := sc.V1PaymentIntents.Retrieve(ctx, paymentIntentID, nil)
	if err != nil {
		return PaymentIntentResult{}, classifyStripeError(err)
	}
	return paymentIntentResult(pi), nil
}

// paymentIntentResult maps a retrieved PaymentIntent to what the reconciler
// reads: status, purpose, captured amount and, for a declined attempt, the
// bank's decline code and the card it declined (last_payment_error, #966).
func paymentIntentResult(pi *stripe.PaymentIntent) PaymentIntentResult {
	res := PaymentIntentResult{
		ID:                  pi.ID,
		Status:              string(pi.Status),
		ClientSecret:        pi.ClientSecret,
		CreatedAt:           pi.Created,
		Purpose:             pi.Metadata["hardcount_purpose"],
		InvoiceID:           pi.Metadata["hardcount_invoice_id"],
		TenantID:            pi.Metadata["hardcount_tenant_id"],
		AmountReceivedCents: pi.AmountReceived,
	}
	// latest_charge is set (unexpanded: its id) once a confirm reached the
	// card network.
	if pi.LatestCharge != nil {
		res.Charged = true
	}
	if lpe := pi.LastPaymentError; lpe != nil {
		res.DeclineCode = declineCodeOf(string(lpe.Type), string(lpe.Code), string(lpe.DeclineCode))
		res.CardMessage = cardErrorMessage(string(lpe.Type), lpe.Msg)
		if lpe.PaymentMethod != nil {
			res.PaymentMethodID = lpe.PaymentMethod.ID
		}
	}
	return res
}

// GetCheckoutSession reads a hosted Checkout Session's outcome (the hosted
// sweep, reconciler_hosted.go).
func (c *LiveStripeClient) GetCheckoutSession(ctx context.Context, sessionID string) (CheckoutSessionResult, error) {
	sc, err := c.client(ctx)
	if err != nil {
		return CheckoutSessionResult{}, err
	}
	sess, err := sc.V1CheckoutSessions.Retrieve(ctx, sessionID, nil)
	if err != nil {
		return CheckoutSessionResult{}, classifyStripeError(err)
	}
	out := CheckoutSessionResult{
		Status:        string(sess.Status),
		PaymentStatus: string(sess.PaymentStatus),
	}
	if sess.PaymentIntent != nil {
		out.PaymentIntentID = sess.PaymentIntent.ID
	}
	if sess.Customer != nil {
		out.CustomerID = sess.Customer.ID
	}
	return out, nil
}
