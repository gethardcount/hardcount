package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// RefundError is a refund request that returned no refund. Unknown says
// whether there may be one all the same:
//
//   - true: the answer was lost or unclear, as after a timeout, a 5xx or a
//     rate limit. Stripe calls the result of a 5xx indeterminate
//     (https://docs.stripe.com/error-low-level#server-errors);
//   - false: Stripe refused, so there is no refund.
//
// NotRun is true when Stripe did not run this request at all: it refused the
// API key, or nothing was sent. Retry refund sends an unclear request again.
// If that one was not run, it says nothing about the first, whose refund may
// still exist.
//
// The credit-note service reads both through OutcomeUnknown and RequestNotRun,
// because it may not import this package.
type RefundError struct {
	Message string
	Unknown bool
	NotRun  bool
}

func (e *RefundError) Error() string { return e.Message }

// OutcomeUnknown reports whether Stripe may have made the refund.
func (e *RefundError) OutcomeUnknown() bool { return e.Unknown }

// RequestNotRun reports whether Stripe ran nothing for this request.
func (e *RefundError) RequestNotRun() bool { return e.NotRun }

// OperatorSafeMessage implements errs.SafeMessageError (ADR-026). It is never
// Stripe's own text.
func (e *RefundError) OperatorSafeMessage() string {
	if e.Unknown {
		return "Stripe didn't confirm whether the refund went through. Don't refund this payment in Stripe. Retry the refund later: Hardcount looks for the refund in Stripe first, then resends the same request. After an error on Stripe's side, Stripe gives that request the same answer for at least 24 hours."
	}
	return "Stripe didn't make the refund, so the customer was not refunded. Check the payment in Stripe and retry the refund; if the card can't take it and no dispute is open, pay the customer back another way and mark the refund as returned another way."
}

// OperatorErrorCode returns the code a charge with no clear answer has too, so
// callers can treat both the same.
func (e *RefundError) OperatorErrorCode() string {
	if e.Unknown {
		return "payment_outcome_unknown"
	}
	return ""
}

// classifyRefundError sorts the error of a refund request as
// classifyStripeError does, except for three HTTP statuses:
//
//   - 409 is unclear. Stripe sends it while another request with the same
//     idempotency key is running, and that one may still make the refund.
//     Taken for a refusal, the next retry would use a new key and refund
//     twice. Stripe says to retry with the same key
//     (https://docs.stripe.com/error-low-level#content-errors).
//   - 429 is unclear. Stripe refuses such a request before it runs. But the
//     Stripe library sends a lost request again by itself, so an earlier try
//     may have run. Retry refund sends the same key again, which is safe
//     either way.
//   - 401 and 403 refuse the API key before anything runs: NotRun. Every try
//     of one call has the same key, so none of them ran
//     (https://docs.stripe.com/api/errors).
func classifyRefundError(err error) *RefundError {
	var se *stripe.Error
	if errors.As(err, &se) {
		switch se.HTTPStatusCode {
		case http.StatusConflict:
			return &RefundError{Message: "stripe refund: conflict: " + stripeErrorMessage(err), Unknown: true}
		case http.StatusTooManyRequests:
			return &RefundError{Message: "stripe refund: rate limited: " + stripeErrorMessage(err), Unknown: true}
		case http.StatusUnauthorized, http.StatusForbidden:
			return &RefundError{Message: "stripe refund: not run: " + stripeErrorMessage(err), NotRun: true}
		}
	}
	pe := classifyStripeError(err)
	return &RefundError{Message: "stripe refund: " + pe.Message, Unknown: pe.Unknown}
}

// StripeRefunder makes and reads refunds at Stripe, in the mode on ctx.
type StripeRefunder struct {
	clients *StripeClients
}

// NewStripeRefunder returns a StripeRefunder. With nil clients, every call
// finds no Stripe keys, as for an account that has none.
func NewStripeRefunder(clients *StripeClients) *StripeRefunder {
	return &StripeRefunder{clients: clients}
}

// StripeConnected returns errs.StripeNotConnected() when the account has no
// Stripe keys for ctx's mode, so a caller can refuse before it changes
// anything. An error reading the keys is returned as itself.
func (r *StripeRefunder) StripeConnected(ctx context.Context) error {
	sc, err := r.clients.ResolveCtx(ctx)
	if err != nil {
		return fmt.Errorf("read Stripe credentials: %w", err)
	}
	if sc == nil {
		return errs.StripeNotConnected()
	}
	return nil
}

// CreateRefund asks Stripe to refund amountCents of a payment, and returns the
// refund's ID and its status now. A card refund is usually succeeded at once.
// Others are pending, and a webhook brings the end.
//
// With the same idempotencyKey, asking again returns the same refund. Every
// caller must give one. Stripe may forget a key after 24 hours, so
// creditNoteID is saved on the refund too, and FindRefundForCreditNote finds
// it by that.
//
// Every error is a *RefundError, which says whether there may be a refund all
// the same.
func (r *StripeRefunder) CreateRefund(ctx context.Context, paymentIntentID string, amountCents int64, idempotencyKey, creditNoteID string) (string, domain.RefundStatus, error) {
	sc, err := r.clients.ResolveCtx(ctx)
	if err != nil {
		// Nothing was sent, so nothing was refunded.
		return "", "", &RefundError{Message: "stripe refund: read Stripe credentials: " + err.Error(), NotRun: true}
	}
	if sc == nil {
		// Nothing was sent, so nothing was refunded.
		return "", "", &RefundError{Message: "stripe refund: " + ErrStripeNotConfigured.Message, NotRun: true}
	}
	params := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(paymentIntentID),
		Amount:        stripe.Int64(amountCents),
	}
	if creditNoteID != "" {
		params.Metadata = map[string]string{"hardcount_cn_id": creditNoteID}
	}
	if idempotencyKey != "" {
		params.IdempotencyKey = stripe.String(idempotencyKey)
	}
	ref, err := sc.V1Refunds.Create(ctx, params)
	if err != nil {
		return "", "", classifyRefundError(err)
	}

	return ref.ID, domain.StripeRefundStatus(ref.Status).CreditNoteRefundStatus(), nil
}

// GetRefund reads a refund's state at Stripe now. Use it before a retry:
// sending the create again with the same key only repeats the old answer.
func (r *StripeRefunder) GetRefund(ctx context.Context, refundID string) (domain.RefundStatus, error) {
	sc, err := r.clients.ResolveCtx(ctx)
	if err != nil {
		return "", fmt.Errorf("stripe get refund: read Stripe credentials: %w", err)
	}
	if sc == nil {
		return "", ErrStripeNotConfigured
	}
	ref, err := sc.V1Refunds.Retrieve(ctx, refundID, nil)
	if err != nil {
		return "", fmt.Errorf("stripe get refund: %s", stripeErrorMessage(err))
	}
	return domain.StripeRefundStatus(ref.Status).CreditNoteRefundStatus(), nil
}

// ReadRefund reads a refund at Stripe: its payment, amount, currency and
// status, and whether Hardcount made it. An operator can record a refund made
// in Stripe as a credit note, and this checks the refund first (ADR-134).
//
// It refuses a status it does not know, because the credit note would save it.
// With no Stripe keys for the mode it returns errs.StripeNotConnected(), a 409
// that says what to do. ErrStripeNotConfigured would be a 502 that says to
// retry, which cannot help.
func (r *StripeRefunder) ReadRefund(ctx context.Context, refundID string) (domain.StripeRefundFacts, error) {
	sc, err := r.clients.ResolveCtx(ctx)
	if err != nil {
		return domain.StripeRefundFacts{}, fmt.Errorf("stripe get refund: read Stripe credentials: %w", err)
	}
	if sc == nil {
		return domain.StripeRefundFacts{}, errs.StripeNotConnected()
	}
	ref, err := sc.V1Refunds.Retrieve(ctx, refundID, nil)
	if err != nil {
		var se *stripe.Error
		if errors.As(err, &se) && se.HTTPStatusCode == http.StatusNotFound {
			return domain.StripeRefundFacts{}, errs.Invalid("stripe_refund_id", "Stripe has no refund "+refundID+" in this mode")
		}
		return domain.StripeRefundFacts{}, fmt.Errorf("stripe get refund: %s", stripeErrorMessage(err))
	}
	facts := domain.StripeRefundFacts{
		ID:                    ref.ID,
		AmountCents:           ref.Amount,
		Currency:              string(ref.Currency),
		Status:                domain.StripeRefundStatus(ref.Status),
		Reason:                string(ref.Reason),
		HardcountCreditNoteID: ref.Metadata["hardcount_cn_id"],
	}
	if ref.PaymentIntent != nil {
		facts.PaymentIntentID = ref.PaymentIntent.ID
	}
	if !facts.Status.Valid() {
		return domain.StripeRefundFacts{}, fmt.Errorf("stripe refund %s has a status Hardcount does not know: %q", refundID, ref.Status)
	}
	return facts, nil
}

// FindRefundForCreditNote looks among a payment's refunds for one made for
// this credit note (hardcount_cn_id) that succeeded or is pending, and returns
// "" when there is none. It finds a refund that Stripe made and whose answer
// was lost.
//
// It skips failed refunds. Retry refund takes what is found here as the note's
// refund, so a failed one would stop it from ever sending a new request.
func (r *StripeRefunder) FindRefundForCreditNote(ctx context.Context, paymentIntentID, creditNoteID string) (string, domain.RefundStatus, error) {
	sc, err := r.clients.ResolveCtx(ctx)
	if err != nil {
		return "", "", fmt.Errorf("stripe list refunds: read Stripe credentials: %w", err)
	}
	if sc == nil {
		return "", "", ErrStripeNotConfigured
	}
	params := &stripe.RefundListParams{PaymentIntent: stripe.String(paymentIntentID)}
	for ref, err := range sc.V1Refunds.List(ctx, params) {
		if err != nil {
			return "", "", fmt.Errorf("stripe list refunds: %s", stripeErrorMessage(err))
		}
		if ref.Metadata["hardcount_cn_id"] != creditNoteID {
			continue
		}
		if status := domain.StripeRefundStatus(ref.Status).CreditNoteRefundStatus(); status != domain.RefundFailed {
			return ref.ID, status, nil
		}
	}
	return "", "", nil
}
