package payment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/stripe/stripe-go/v82"
)

// NewStripeClient is the one place production code makes a Stripe client
// (forbidigo checks it). Every error of its calls is a stripeCallError,
// which is safe to log, save and return.
func NewStripeClient(secretKey string) *stripe.Client {
	return newStripeClient(secretKey, stripeHTTPClient)
}

func newStripeClient(secretKey string, hc *http.Client) *stripe.Client {
	b := stripe.NewBackendsWithConfig(&stripe.BackendConfig{
		HTTPClient: hc,
		// stripe-go writes each refusal it gets, except a 402, to stderr as
		// the whole error. The caller logs the error, so nothing is lost.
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

// customerWrite matches the path of a customer create or update.
var customerWrite = regexp.MustCompile(`^/v1/customers(/[^/]+)?$`)

// unreadableStatus finds the HTTP status in stripe-go's error for an answer
// that is not JSON, such as a gateway's HTML page.
var unreadableStatus = regexp.MustCompile(`response status: (\d+)`)

// safeStripeError gives a failed call its safe text:
//   - Stripe refused: its message, then the HTTP status, code, parameter and
//     request ID. A customer create or update leaves the message out, because
//     Stripe repeats a malformed email or phone in it.
//   - No answer (a timeout, a dropped connection): the error as it is. It
//     names the address called and nothing that was sent in the body.
//   - An answer stripe-go could not read: the HTTP status only, because
//     stripe-go's text quotes the answer.
func safeStripeError(method, path string, err error) error {
	if err == nil {
		return nil
	}
	var se *stripe.Error
	if errors.As(err, &se) {
		msg := se.Msg
		if msg == "" || (method == http.MethodPost && customerWrite.MatchString(path)) {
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
	if errors.As(err, &noAnswer) || errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	text := "Stripe's answer could not be read"
	if m := unreadableStatus.FindStringSubmatch(err.Error()); m != nil {
		text += " (HTTP " + m[1] + ")"
	}
	return &stripeCallError{text: text, err: err}
}
