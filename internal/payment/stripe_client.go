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
)

// stripeErrorMessage is Stripe's own sentence for a refusal, or its error code
// when there is no sentence. An error that is not Stripe's keeps its text.
func stripeErrorMessage(err error) string {
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) {
		if stripeErr.Msg != "" {
			return stripeErr.Msg
		}
		return string(stripeErr.Code)
	}
	return err.Error()
}

// PaymentError is a charge that did not succeed. When Unknown is true nobody
// knows whether the card was charged, as after a timeout or a 5xx. Never treat
// that as a decline; the reconciler asks Stripe later.
type PaymentError struct {
	Message         string
	DeclineCode     string // why the card was refused (insufficient_funds, lost_card, …): see declineCodeOf
	PaymentIntentID string // set when Stripe returned a PI object alongside the error
	Unknown         bool
	// CardMessage is Stripe's message for a card error, and empty for any
	// other. Only this one may be shown to the customer (cardErrorMessage).
	CardMessage string
	// Card is true when the card was refused, with or without a decline code.
	// An invalid request is not that.
	Card bool
}

func (e *PaymentError) Error() string { return e.Message }

// ChargedNotSavedError is a charge that succeeded at Stripe and could not be
// saved here. The invoice stays unknown, so nothing charges it again, and the
// webhook or the reconciler records the payment.
type ChargedNotSavedError struct {
	PaymentIntentID string
	Cause           error // why the settle failed
}

func (e *ChargedNotSavedError) Error() string {
	return "charged by " + e.PaymentIntentID + ", but the settle failed: " + e.Cause.Error()
}

func (e *ChargedNotSavedError) Unwrap() error { return e.Cause }

// LogLevel returns the level to log this error at:
//
//   - ERROR: the outcome is unknown, or Stripe refused the request itself;
//   - INFO: the card was refused, with a decline code. That is an ordinary
//     outcome;
//   - WARN: the card was refused without one.
func (e *PaymentError) LogLevel() slog.Level {
	switch {
	case e.Unknown || !e.Card:
		return slog.LevelError
	case e.DeclineCode != "":
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// OperatorSafeMessage returns the sentence for the API's answer
// (errs.SafeMessageError, ADR-026):
//
//   - with a decline code: our own sentence for it (decline_codes.go), after
//     "Card was declined: " unless it says so itself;
//   - a card error without one: Stripe's sentence, which is written for the
//     cardholder, or else "Card was declined.";
//   - anything else: a fixed sentence, because Stripe's text is then about the
//     request.
func (e *PaymentError) OperatorSafeMessage() string {
	if domain.IsAuthenticationRequired(e.DeclineCode) {
		// The card was not declined. It works once the customer confirms the
		// payment, which they cannot do in a charge made without them.
		return customerMustConfirmMessage
	}
	if e.DeclineCode != "" {
		why := declineCodeToOperatorMessage(e.DeclineCode)
		if strings.HasPrefix(why, "The card was declined") {
			return why
		}
		return "Card was declined: " + why
	}
	if e.Card {
		// An expired card, for example. Stripe's sentence says why, when there
		// is one.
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

// OperatorErrorCode returns the error code for the API's answer:
//
//   - payment_outcome_unknown when Stripe gave no clear answer, so the card
//     may have been charged;
//   - authentication_required when the customer must confirm the payment, so a
//     caller knows to send them the payment page;
//   - "" otherwise. respond.FromError then uses card_declined for a card error
//     and provider_error for the rest.
func (e *PaymentError) OperatorErrorCode() string {
	switch {
	case e.Unknown:
		return "payment_outcome_unknown"
	case e.Card && domain.IsAuthenticationRequired(e.DeclineCode):
		return domain.AuthenticationRequiredCode
	}
	return ""
}

// CardError reports whether the card did not pay, because the bank declined it
// or wants the customer to confirm. The API answers 402.
func (e *PaymentError) CardError() bool { return e.Card }

// humanizeDeclineCode turns a decline code into words: "card_declined" becomes
// "Card declined". It is for codes that have no sentence of their own.
func humanizeDeclineCode(code string) string {
	s := strings.ReplaceAll(code, "_", " ")
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ErrPaymentTransient means this charge took no money and was not declined. No
// caller marks the invoice failed for it: the automatic charge tries again
// later, and Collect payment answers 503, or 502 for a refused key. errors.Is
// finds it in:
//
//   - notSentError: stopped before the first request to Stripe;
//   - notConfirmedError: stopped after the create, before the confirm;
//   - a 429 to the create, which leaves at most an unconfirmed payment;
//   - StripeKeyError: Stripe refused the key, or there is none.
//
// At the confirm the invoice is unknown already, and the Reconciler asks
// Stripe. A key refused there still matches this error (AtConfirm). A 429
// there does not, and is an unknown outcome: the Stripe library may have sent
// the confirm twice, and the first may still charge the card.
var ErrPaymentTransient = errors.New("payment attempt skipped; timeout before Stripe, or Stripe rate limit")

// notSentError is a charge that stopped before its first request to Stripe.
// cause says what stopped it, and err is the error behind that, or nil.
// errors.Is also finds domain.ErrChargeNotConfirmed and ErrPaymentTransient in
// it.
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

// notConfirmedError is a charge that stopped before its confirm, when its
// create may have reached Stripe. errors.Is also finds
// domain.ErrChargeNotConfirmed and ErrPaymentTransient in it.
type notConfirmedError struct{ err error }

func (e *notConfirmedError) Error() string { return e.err.Error() }

func (e *notConfirmedError) Unwrap() error { return e.err }

func (e *notConfirmedError) Is(target error) bool {
	return target == domain.ErrChargeNotConfirmed || target == ErrPaymentTransient //nolint:errorlint // Is compares the sentinels themselves
}

// ErrStripeCredentialsUnavailable means the tenant's Stripe key could not be
// read, so nothing was sent. Nothing can be running at Stripe, so the charge
// gives its hold back (ADR-127).
var ErrStripeCredentialsUnavailable error = &notSentError{cause: "Stripe credentials could not be read"}

// StripeKeyError is a charge that did not run because Stripe refused the
// tenant's key (401, or 403 for a key without the permission), or because
// there is no key for this mode. The card is not at fault: the invoice is not
// marked failed and the customer gets no email. The operator is told
// (reportUnusableKey).
//
// It wraps ErrPaymentTransient, so a charge is tried again later. It must not
// be or wrap a *PaymentError, which the automatic charge and Collect would
// count as a decline. ErrStripeNotConfigured is one, so that is not wrapped
// either.
type StripeKeyError struct {
	Reason  string // StripeKeyRejected or StripeKeyNotConfigured
	Message string // Stripe's own sentence; empty for not_configured
	// AtConfirm is true when the key was refused at the confirm. The invoice
	// is then unknown, and cannot be collected again until the reconciler has
	// read the payment, which needs a working key.
	AtConfirm bool
	// NotACharge is true when the refused call charges nothing, such as making
	// a card setup page. The answer then says to try again, not to collect
	// again.
	NotACharge bool
}

// The reasons of a StripeKeyError, and the label values of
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

// OperatorSafeMessage implements errs.SafeMessageError. It leaves out Stripe's
// sentence, which has the key's last characters. That goes to the log and the
// Settings notice.
func (e *StripeKeyError) OperatorSafeMessage() string {
	if e.AtConfirm {
		return "Stripe refused this account's API key while the payment was being confirmed, so its outcome is not known yet. Update the key under Settings → Payments. Hardcount then reads the payment from Stripe and records the result; collecting again is refused until it has."
	}
	if e.NotACharge {
		return "Stripe refused this account's API key. Update the key under Settings → Payments, then try again."
	}
	return "Stripe refused this account's API key (or none is connected for this mode). Nothing was charged. Update the key under Settings → Payments, then collect again."
}

// OperatorErrorCode tells a caller that this was not a decline.
func (e *StripeKeyError) OperatorErrorCode() string { return "stripe_key_unusable" }

// KeyRefusal returns a StripeKeyError when Stripe refused the key itself (401,
// or 403 for a key without the permission), and nil for any other error.
func KeyRefusal(err error) *StripeKeyError {
	var se *stripe.Error
	if errors.As(err, &se) && (se.HTTPStatusCode == http.StatusUnauthorized || se.HTTPStatusCode == http.StatusForbidden) {
		return &StripeKeyError{Reason: StripeKeyRejected, Message: se.Msg}
	}
	return nil
}

// BelowMinimumError means the amount is below the least Stripe charges (code
// amount_too_small). Nothing was made or charged, and asking again gets the
// same answer with any card. domain.ErrBelowMinimumCharge says what Hardcount
// then does.
//
// It must not be or wrap a *PaymentError, which would count as a decline, nor
// ErrPaymentTransient, which would ask Stripe again on every run.
type BelowMinimumError struct {
	Message string // Stripe's sentence; it names the minimum
}

func (e *BelowMinimumError) Error() string {
	return "below Stripe's minimum charge: " + e.Message
}

func (e *BelowMinimumError) Unwrap() error { return domain.ErrBelowMinimumCharge }

// belowMinimumOf returns a BelowMinimumError when err is that refusal, and nil
// otherwise. It looks at the code, because Stripe may change the message.
func belowMinimumOf(err error) *BelowMinimumError {
	var se *stripe.Error
	if errors.As(err, &se) && se.Code == stripe.ErrorCodeAmountTooSmall {
		return &BelowMinimumError{Message: stripeErrorMessage(err)}
	}
	return nil
}

// IsDefiniteRefusal reports whether Stripe refused a create so clearly that
// nothing was made. That is a 4xx, except:
//
//   - 409: another request with the same idempotency key may be running;
//   - 429: an earlier try of the same request may have run;
//   - an idempotency_error: the key was used before, so an earlier request
//     reached Stripe.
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

// isRateLimited reports whether Stripe refused the request with a 429. This
// request then did nothing. An earlier one with the same key may have: the
// Stripe library sends a request again after a network error, and the first
// may still be running.
func isRateLimited(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && se.HTTPStatusCode == http.StatusTooManyRequests
}

// declineCodeOf returns the code that says why a card was refused: the error's
// decline_code, or else the error's own code if the customer must act on it
// (domain.NeedsCustomerAction). Stripe sends some reasons either way, such as
// incorrect_number (https://docs.stripe.com/testing#declined-payments). Any
// other error code is left out, so Stripe's message is shown for it.
func declineCodeOf(errType, code, declineCode string) string {
	// The customer must confirm the payment. Because the charge sets
	// error_on_requires_action, Stripe sends this with another decline code,
	// authentication_not_handled. It asks the same of the customer, so return
	// the one code for both.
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

// cardErrorMessage returns Stripe's message for a card error, and "" for any
// other. Stripe says only those can be shown to customers
// (https://docs.stripe.com/api/errors). The others are written for developers.
func cardErrorMessage(errType, msg string) string {
	if errType != string(stripe.ErrorTypeCard) {
		return ""
	}
	return msg
}

// classifyStripeError turns an error from Stripe's library into a
// PaymentError. An error that is not Stripe's is unknown, because the request
// may have reached Stripe.
func classifyStripeError(err error) *PaymentError {
	if err == nil {
		return nil
	}
	var stripeErr *stripe.Error
	if !errors.As(err, &stripeErr) {
		return &PaymentError{Message: err.Error(), Unknown: true}
	}

	pe := &PaymentError{
		Message:     stripeErrorMessage(err),
		DeclineCode: declineCodeOf(string(stripeErr.Type), string(stripeErr.Code), string(stripeErr.DeclineCode)),
		CardMessage: cardErrorMessage(string(stripeErr.Type), stripeErr.Msg),
	}
	if stripeErr.PaymentIntent != nil {
		pe.PaymentIntentID = stripeErr.PaymentIntent.ID
	}

	// A 409 is unknown, whatever its type. The Stripe library sends a request
	// again after a dropped connection, and while the first is still running
	// Stripe answers the second with a 409. The first can still charge the
	// card. Taken as a failure, the next charge would use a new key and charge
	// it twice.
	if stripeErr.HTTPStatusCode == http.StatusConflict {
		pe.Unknown = true
		// Drop any decline code: this was no decline. Saved on the attempt, it
		// would stop Collect from charging the card (RetryBlockingDecline).
		pe.DeclineCode = ""
		return pe
	}

	switch stripeErr.Type {
	case stripe.ErrorTypeCard:
		// The card was refused, so nothing was charged.
		pe.Unknown, pe.Card = false, true
	case stripe.ErrorTypeInvalidRequest:
		// Stripe refused the request, so nothing was charged.
		pe.Unknown = false
	case stripe.ErrorTypeIdempotency:
		// Unknown, not a refusal. The key was used before with other values,
		// so an earlier request reached Stripe, and its payment may be running
		// now. Taken as a failure, the next charge would make a second
		// payment. The caller logs the key, and the operator can search
		// Stripe's dashboard by it.
		pe.Unknown = true
	case stripe.ErrorTypeAPI:
		// A 5xx: Stripe may or may not have done it.
		pe.Unknown = true
	default:
		// A type we do not know: take it as unknown, which is safe.
		pe.Unknown = true
	}
	return pe
}

// ErrStripeNotConfigured means the tenant has no Stripe key for this mode. The
// API would answer it with a 502 that says to retry. So a request handler
// returns errs.StripeNotConnected() instead, a 409 that says to connect Stripe
// under Settings.
var ErrStripeNotConfigured = &PaymentError{Message: "stripe not configured for this mode"}

// ErrNoSavedCard means the Stripe customer has no card: the customer paid
// without saving it. Any other error of FetchCardDetails is a failed read, and
// must be tried again.
var ErrNoSavedCard = errors.New("no saved card on the Stripe customer")

// LiveStripeClient makes and reads payments at Stripe, in test mode too, in
// spite of its name. It takes the tenant and the mode from ctx. A background
// job must put the tenant there first (auth.WithTenantID), or the call fails
// and nothing reaches Stripe.
//
// It implements StripeClient.
type LiveStripeClient struct {
	clients *StripeClients
}

// NewLiveStripeClient returns a LiveStripeClient, or nil when clients cannot
// look up keys.
func NewLiveStripeClient(clients *StripeClients) *LiveStripeClient {
	if !clients.Has() {
		return nil
	}
	return &LiveStripeClient{clients: clients}
}

// client returns the Stripe client for the tenant and mode on ctx. The error
// is ErrStripeNotConfigured when there is no key, and
// ErrStripeCredentialsUnavailable when the key could not be read, which can be
// tried again.
func (c *LiveStripeClient) client(ctx context.Context) (*stripe.Client, error) {
	// c is nil in a caller that was made without StripeClients.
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

// CreateUnconfirmedPaymentIntent makes the payment of one charge without
// confirming it, so no money can move yet (ADR-137). The caller saves its ID
// on the invoice and then calls ConfirmPaymentIntent. off_session and
// error_on_requires_action are set there: Stripe takes off_session only with a
// confirm.
func (c *LiveStripeClient) CreateUnconfirmedPaymentIntent(ctx context.Context, params PaymentIntentParams) (PaymentIntentResult, error) {
	sc, err := c.client(ctx)
	if errors.Is(err, ErrStripeNotConfigured) {
		return PaymentIntentResult{}, &StripeKeyError{Reason: StripeKeyNotConfigured}
	}
	if err != nil {
		return PaymentIntentResult{}, err
	}
	if params.StripePaymentMethodID == "" {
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
		PaymentMethod:      stripe.String(params.StripePaymentMethodID),
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		Params: stripe.Params{
			IdempotencyKey: stripe.String(SentIdempotencyKey(params.IdempotencyKey, params.StripePaymentMethodID)),
		},
		Metadata:    metadata,
		Description: stripe.String(params.Description),
	})
	if err != nil {
		return PaymentIntentResult{}, classifyPaymentIntentWriteError(err)
	}
	return PaymentIntentResult{ID: pi.ID, Status: string(pi.Status)}, nil
}

// ConfirmPaymentIntent confirms a payment, which is when money moves. The
// invoice must have the payment's ID by now (StampPendingConfirm), so that the
// Reconciler can read it after an unclear answer.
//
// Stripe may refuse with payment_intent_unexpected_state. That is no decline:
// an earlier confirm of this payment has gone through. So the payment is read,
// and its real state returned. Taken as a failure, it would mark a paid
// invoice failed.
func (c *LiveStripeClient) ConfirmPaymentIntent(ctx context.Context, paymentIntentID string, params PaymentIntentParams) (PaymentIntentResult, error) {
	sc, err := c.client(ctx)
	if errors.Is(err, ErrStripeNotConfigured) {
		return PaymentIntentResult{}, &StripeKeyError{Reason: StripeKeyNotConfigured}
	}
	if err != nil {
		return PaymentIntentResult{}, err
	}
	pi, err := sc.V1PaymentIntents.Confirm(ctx, paymentIntentID, &stripe.PaymentIntentConfirmParams{
		PaymentMethod:         stripe.String(params.StripePaymentMethodID),
		OffSession:            stripe.Bool(true),
		ErrorOnRequiresAction: stripe.Bool(true),
		Params: stripe.Params{
			IdempotencyKey: stripe.String(SentIdempotencyKey(params.IdempotencyKey, params.StripePaymentMethodID) + "_confirm"),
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
		// Name the payment only for a card error, when a bank has answered.
		// The caller tells the two apart by it: a decline is reported to the
		// customer, and a request that Stripe refused is not. Stripe may put
		// the payment on the error in both cases.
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
	return PaymentIntentResult{ID: pi.ID, Status: string(pi.Status)}, nil
}

// classifyPaymentIntentWriteError sorts the error of a create or a confirm: a
// 429, a refused key and an amount below the minimum each have their own
// error, and classifyStripeError does the rest.
func classifyPaymentIntentWriteError(err error) error {
	if isRateLimited(err) {
		return fmt.Errorf("%w: stripe rate limit: %v", ErrPaymentTransient, err)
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

	// Find the newest card.
	var latest *stripe.PaymentMethod
	for pm, err := range sc.V1PaymentMethods.List(ctx, &stripe.PaymentMethodListParams{
		Customer: stripe.String(stripeCustomerID),
		Type:     stripe.String("card"),
	}) {
		if err != nil {
			// Return the error. It does not mean there is no card, and part of
			// the list could give an older card as the newest.
			return CardDetails{}, fmt.Errorf("list cards for customer %s: %w", stripeCustomerID, classifyStripeError(err))
		}
		if latest == nil || pm.Created > latest.Created {
			latest = pm
		}
	}
	if latest == nil || latest.Card == nil {
		return CardDetails{}, fmt.Errorf("customer %s: %w", stripeCustomerID, ErrNoSavedCard)
	}

	// Do not change Stripe's default card here. It follows Hardcount's, and
	// the payment-methods service sets it (ADR-053).
	return CardDetails{
		StripePaymentMethodID: latest.ID,
		Brand:                 string(latest.Card.Brand),
		Last4:                 latest.Card.Last4,
		ExpMonth:              int(latest.Card.ExpMonth),
		ExpYear:               int(latest.Card.ExpYear),
	}, nil
}

// FetchCardForPaymentIntent returns the card that a payment was made with. It
// works for a card the customer did not save too, unlike FetchCardDetails,
// which returns the customer's newest saved card (ADR-020).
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
		// Not paid by card, or Stripe returned only an ID: there is no card to
		// show.
		return CardDetails{}, nil
	}
	// Prefer DisplayBrand. A card can have two brands, such as Cartes
	// Bancaires and Visa, and this is the one the customer chose. Older Stripe
	// API versions leave it empty. Both are in lower case;
	// invoice.brandDisplayName makes the name to show.
	brand := pi.PaymentMethod.Card.DisplayBrand
	if brand == "" {
		brand = string(pi.PaymentMethod.Card.Brand)
	}
	return CardDetails{
		StripePaymentMethodID: pi.PaymentMethod.ID,
		Brand:                 brand,
		Last4:                 pi.PaymentMethod.Card.Last4,
		ExpMonth:              int(pi.PaymentMethod.Card.ExpMonth),
		ExpYear:               int(pi.PaymentMethod.Card.ExpYear),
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

// GetPaymentIntent reads a payment's state at Stripe now. If that fails for
// any reason, the reconciler leaves the invoice as it is and tries again
// later.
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

// paymentIntentResult takes from a Stripe payment what the reconciler needs.
// For a declined one that includes the bank's code and the card, from
// last_payment_error.
func paymentIntentResult(pi *stripe.PaymentIntent) PaymentIntentResult {
	res := PaymentIntentResult{
		ID:                  pi.ID,
		Status:              string(pi.Status),
		Purpose:             pi.Metadata["hardcount_purpose"],
		InvoiceID:           pi.Metadata["hardcount_invoice_id"],
		TenantID:            pi.Metadata["hardcount_tenant_id"],
		AmountReceivedCents: pi.AmountReceived,
	}
	// latest_charge is set once a confirm has reached the card network.
	if pi.LatestCharge != nil {
		res.Charged = true
	}
	if lpe := pi.LastPaymentError; lpe != nil {
		res.DeclineCode = declineCodeOf(string(lpe.Type), string(lpe.Code), string(lpe.DeclineCode))
		res.CardMessage = cardErrorMessage(string(lpe.Type), lpe.Msg)
		if lpe.PaymentMethod != nil {
			res.StripePaymentMethodID = lpe.PaymentMethod.ID
		}
	}
	return res
}

// GetCheckoutSession reads what became of a payment page
// (reconciler_hosted.go).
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
