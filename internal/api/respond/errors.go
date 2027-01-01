package respond

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/logging"
)

// operatorCodeError is an error that names the code FromError answers in
// place of its default (card_declined for a declined card, provider_error
// for any other SafeMessageError). payment_outcome_unknown is one: the
// provider never answered, and the charge may have gone through. An empty
// code keeps the default.
// In these names, "operator" means the business that runs Hardcount
// (docs/glossary.md). It reads this answer in the dashboard or through the
// API.
type operatorCodeError interface {
	error
	OperatorErrorCode() string
}

// cardError is a provider error the customer's card caused: the bank
// declined it, or wants the customer to confirm the payment. FromError
// answers it 402.
type cardError interface {
	error
	CardError() bool
}

// leveledError is an error that names the level it is logged at, such as a
// declined card, which is an ordinary outcome and not a fault.
type leveledError interface {
	error
	LogLevel() slog.Level
}

// FromError writes the answer for an error that a service or store returned.
// The error's kind decides the status, never its text. The first row that fits
// is used. Where the code is marked *, the DomainError's Code replaces it:
//
//	kind                   status  code                                      message
//	errs.ErrUnavailable    503     unavailable*, and Retry-After: 1          the DomainError's own, else a fixed retry text
//	errs.ErrNotFound       404     not_found*                                "<resource> not found", or the DomainError's own if it has a Code
//	errs.ErrAlreadyExists  409     already_exists*                           err.Error()
//	errs.ErrInvalidState   409     invalid_state*                            err.Error()
//	errs.ErrForbidden      403     forbidden                                 err.Error()
//	errs.ErrValidation     422     validation_error*                         err.Error()
//	cardError              402     card_declined, or its OperatorErrorCode   its OperatorSafeMessage()
//	errs.SafeMessageError  502     provider_error, or its OperatorErrorCode  its OperatorSafeMessage()
//	the request's deadline 504     timeout                                   a fixed text (Timeout)
//	anything else          500     internal_error                            a generic message
//
// A 409 or 422 names the DomainError's Field as its param. A 402 means that
// the request was fine but the card did not pay. A 502 means that the provider
// refused the request or did not answer. Only the request's own time limit
// gives a 504; a shorter one inside it gives a 500.
//
// The 402, 500, 502, 503 and 504 answers are logged. The others are for the
// client to fix. The level is ERROR, or WARN when the client has gone
// (logging.ErrorLevel). The error of a 402 or 502 may choose its own
// (leveledError). A nil err writes nothing.
func FromError(w http.ResponseWriter, r *http.Request, err error, resource string) {
	if err == nil {
		return
	}
	field := errs.Field(err)
	code := errs.Code(err)

	switch {
	case errors.Is(err, errs.ErrUnavailable):
		// Answer an errs.ErrUnavailable error with its 503 before testing
		// any other kind. Its cause may be a not-found, and the client must
		// get a 503 it can retry, not a 404.
		unavailable(w, r, err, code, resource)

	case errors.Is(err, errs.ErrNotFound):
		if code != "" {
			Error(w, r, http.StatusNotFound, code, domainMessage(err, err.Error()))
		} else {
			NotFound(w, r, resource)
		}

	case errors.Is(err, errs.ErrAlreadyExists):
		ConflictCoded(w, r, field, code, err.Error())

	case errors.Is(err, errs.ErrInvalidState):
		if code == "" {
			code = "invalid_state"
		}
		writeError(w, r, http.StatusConflict, code, field, err.Error())

	case errors.Is(err, errs.ErrForbidden):
		Forbidden(w, r, err.Error())

	case errors.Is(err, errs.ErrValidation):
		ValidationCoded(w, r, field, code, err.Error())

	default:
		if sme, ok := errors.AsType[errs.SafeMessageError](err); ok {
			level := logging.ErrorLevel(r.Context(), err)
			if le, ok := errors.AsType[leveledError](err); ok {
				level = le.LogLevel()
			}
			slog.Log(r.Context(), level, "safe-message error returned",
				"error", err,
				"resource", resource,
			)
			status, code := http.StatusBadGateway, "provider_error"
			if ce, ok := sme.(cardError); ok && ce.CardError() {
				status, code = http.StatusPaymentRequired, "card_declined"
			}
			if oc, ok := errors.AsType[operatorCodeError](err); ok && oc.OperatorErrorCode() != "" {
				code = oc.OperatorErrorCode()
			}
			Error(w, r, status, code, sme.OperatorSafeMessage())
			return
		}

		// The body says nothing of err: support finds it in the log by the
		// request ID.
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "unhandled error",
			"error", err,
			"resource", resource,
		)
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			Timeout(w, r)
			return
		}
		InternalError(w, r)
	}
}

// unavailable answers an errs.Unavailable refusal. Its cause is a raw server
// error, so it goes to the log and the body carries the DomainError's own
// message.
func unavailable(w http.ResponseWriter, r *http.Request, err error, code, resource string) {
	slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "request refused as unavailable; the client may send it again",
		"error", err,
		"resource", resource,
	)
	if code == "" {
		code = "unavailable"
	}
	w.Header().Set("Retry-After", "1")
	Error(w, r, http.StatusServiceUnavailable, code, domainMessage(err, "the request could not be completed — please retry"))
}

// domainMessage returns the Message of the first DomainError in err's chain,
// without the prefixes its callers added, which name internal steps and ids.
// It returns otherwise when the chain has no DomainError or that Message is
// empty.
func domainMessage(err error, otherwise string) string {
	if de, ok := errors.AsType[*errs.DomainError](err); ok && de.Message != "" {
		return de.Message
	}
	return otherwise
}
