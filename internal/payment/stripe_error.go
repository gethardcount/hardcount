package payment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/stripe/stripe-go/v82"
)

// NewStripeClient is the one place production code makes a Stripe client
// (forbidigo checks it). Every error of its calls is a stripeCallError,
// which is safe to log, save and return. A request times out after 30 seconds.
func NewStripeClient(secretKey string) *stripe.Client {
	return newStripeClient(secretKey, stripeHTTPClient)
}

func newStripeClient(secretKey string, hc *http.Client) *stripe.Client {
	b := stripe.NewBackendsWithConfig(&stripe.BackendConfig{
		HTTPClient: hc,
		// Turns off stripe-go's own logger. It writes each refusal, except a
		// 402, to stderr as the whole error, customer data included.
		LeveledLogger: &stripe.LeveledLogger{Level: stripe.LevelNull},
	})
	return stripe.NewClient(secretKey, stripe.WithBackends(&stripe.Backends{
		API:         safeErrorBackend{b.API},
		Connect:     safeErrorBackend{b.Connect},
		Uploads:     safeErrorBackend{b.Uploads},
		MeterEvents: safeErrorBackend{b.MeterEvents},
	}))
}

// safeErrorBackend sends requests as stripe-go does and returns each error as
// a stripeCallError.
type safeErrorBackend struct{ stripe.Backend }

func (b safeErrorBackend) Call(method, path, key string, params stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	return safeStripeError(method, path, b.Backend.Call(method, path, key, params, v))
}

func (b safeErrorBackend) CallStreaming(method, path, key string, params stripe.ParamsContainer, v stripe.StreamingLastResponseSetter) error {
	return safeStripeError(method, path, b.Backend.CallStreaming(method, path, key, params, v))
}

func (b safeErrorBackend) CallRaw(method, path, key string, body []byte, params *stripe.Params, v stripe.LastResponseSetter) error {
	return safeStripeError(method, path, b.Backend.CallRaw(method, path, key, body, params, v))
}

func (b safeErrorBackend) CallMultipart(method, path, key, boundary string, body *bytes.Buffer, params *stripe.Params, v stripe.LastResponseSetter) error {
	return safeStripeError(method, path, b.Backend.CallMultipart(method, path, key, boundary, body, params, v))
}

// stripeCallError is a failed Stripe call whose text holds no customer data.
// stripe-go's own text is the whole error as JSON, and for a payment that has
// the customer's email, name, phone and card. errors.As still finds the
// *stripe.Error: read its fields, and never print it.
type stripeCallError struct {
	text string
	err  error
}

func (e *stripeCallError) Error() string { return e.text }
func (e *stripeCallError) Unwrap() error { return e.err }

// customerWritePath matches the path of a customer create or update.
var customerWritePath = regexp.MustCompile(`^/v1/customers(/[^/]+)?$`)

// unreadableStatus finds the HTTP status in stripe-go's error for an answer
// that is not JSON, such as a gateway's HTML page.
var unreadableStatus = regexp.MustCompile(`response status: (\d+)`)

// safeStripeError gives a failed call its safe text:
//   - Stripe refused: its message, then the HTTP status, code, parameter and
//     request ID. A customer create or update leaves the message out, because
//     Stripe repeats a malformed email or phone in it.
//   - No answer (a timeout, a dropped connection, a cancelled caller): the
//     error as it is. It names the address called, which for a list holds the
//     filters, so never filter a list by email.
//   - Anything else, mostly an answer stripe-go could not read: a fixed
//     sentence, because stripe-go's text can quote the answer. It has the
//     HTTP status when stripe-go gives it.
func safeStripeError(method, path string, err error) error {
	if err == nil {
		return nil
	}
	var se *stripe.Error
	if errors.As(err, &se) {
		msg := se.Msg
		if msg == "" || (method == http.MethodPost && customerWritePath.MatchString(path)) {
			msg = "Stripe refused the request"
		}
		facts := []string{fmt.Sprintf("HTTP %d", se.HTTPStatusCode)}
		if se.Code != "" {
			facts = append(facts, "code "+string(se.Code))
		}
		if se.Param != "" {
			facts = append(facts, "param "+se.Param)
		}
		if se.RequestID != "" {
			facts = append(facts, "request "+se.RequestID)
		}
		return &stripeCallError{text: msg + " (" + strings.Join(facts, ", ") + ")", err: err}
	}
	var noAnswer net.Error
	if errors.As(err, &noAnswer) || errors.Is(err, context.Canceled) {
		return err
	}
	text := "the Stripe call failed without a readable answer"
	if m := unreadableStatus.FindStringSubmatch(err.Error()); m != nil {
		text += " (HTTP " + m[1] + ")"
	}
	return &stripeCallError{text: text, err: err}
}
