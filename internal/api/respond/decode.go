package respond

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"

	kjson "sigs.k8s.io/json"
)

// DecodeOption changes what DecodeStrict, DecodeBody and DecodeValue accept:
// EmptyBodyOK or ReadOnly.
type DecodeOption func(*decodeRule)

// decodeRule holds the DecodeOptions one decode runs with.
type decodeRule struct {
	emptyOK  bool
	readOnly []string
}

// EmptyBodyOK accepts no body, only whitespace, or `null`, for a route whose
// body is optional. v then keeps the values it had. A body that is present
// gets every check DecodeStrict lists.
func EmptyBodyOK(r *decodeRule) { r.emptyOK = true }

// ReadOnly refuses top-level keys that the request type declares but the
// server sets (id, tenant_id, created_at). It is for a route that decodes
// the type it returns. Without this option, those keys are accepted and
// ignored.
func ReadOnly(keys ...string) DecodeOption {
	return func(r *decodeRule) { r.readOnly = append(r.readOnly, keys...) }
}

// BodyError says why DecodeBody refused a body. Field is the refused key. It
// is empty when the body is not valid JSON for the type.
type BodyError struct {
	Field    string
	ReadOnly bool
	Err      error
}

func (e *BodyError) Error() string {
	switch {
	case e.ReadOnly:
		return fmt.Sprintf("%s is set by the server and cannot be sent", e.Field)
	case e.Field != "":
		return fmt.Sprintf("unknown field %q", e.Field)
	default:
		return "invalid JSON body"
	}
}

func (e *BodyError) Unwrap() error { return e.Err }

// DecodeStrict decodes the request body into v and refuses a body that does
// not fit v exactly. On a refusal it writes the response and returns false;
// the handler must then return. It refuses:
//
//   - anything but one JSON value: 400 "invalid JSON body";
//   - a body over the size cap the router sets with http.MaxBytesReader:
//     413 payload_too_large;
//   - a key, at any depth, that matches no field of v's type exactly, case
//     included: 422 with param set to the key;
//   - a top-level key named in ReadOnly: 422 with param set to the key;
//   - on a route that takes no body (NoBody), a body with any key: 422.
//
// encoding/json drops unknown keys without a word. Without these checks, a
// misspelled `billing_time` would create a subscription billed on the
// default with a 201, and a PATCH with a misspelled field would answer 200
// and change nothing.
//
// Every request body Hardcount defines is decoded this way. The exceptions
// are the Stripe and Postmark webhooks and the LiteLLM callback, whose
// senders add fields when they like.
//
// Decode the body before changing anything. A refused body then frees the
// request's Idempotency-Key (TrackBodyRefusal), so the corrected request
// with the same key runs.
func DecodeStrict(w http.ResponseWriter, r *http.Request, v any, opts ...DecodeOption) bool {
	if err := DecodeBody(r, v, opts...); err != nil {
		WriteBodyError(w, r, err)
		return false
	}
	return true
}

// NoBody is the rule for a route that takes no body. It lists no field, so
// a body with any field is a 422 naming that field. No body, `{}` and
// `null` are accepted. Call it before the handler does anything else. On a
// refusal it writes the response and returns false. The handler must
// return on false.
func NoBody(w http.ResponseWriter, r *http.Request) bool {
	return DecodeStrict(w, r, &struct{}{}, EmptyBodyOK)
}

// DecodeBody is DecodeStrict for a handler that answers some refusals its
// own way, such as the usage batch's 413. It returns a *BodyError. Pass any
// error the handler does not answer itself to WriteBodyError.
func DecodeBody(r *http.Request, v any, opts ...DecodeOption) error {
	return decodeBody(r, v, ruleOf(opts))
}

// WriteBodyError writes the response for a DecodeBody error: a 413 for a
// body over the router's cap (BodyTooLarge), a 422 naming the field for a
// refused key, otherwise a 400 "invalid JSON body". It marks the request as
// refused for TrackBodyRefusal.
func WriteBodyError(w http.ResponseWriter, r *http.Request, err error) {
	if refused, ok := r.Context().Value(bodyRefusalKey{}).(*atomic.Bool); ok {
		refused.Store(true)
	}
	if BodyTooLarge(w, r, err) {
		return
	}
	if be, ok := errors.AsType[*BodyError](err); ok && be.Field != "" {
		ValidationField(w, r, be.Field, be.Error())
		return
	}
	BadRequest(w, r, "invalid JSON body")
}

// BodyTooLarge answers a body read that stopped at the router's cap
// (http.MaxBytesReader). If err holds an *http.MaxBytesError, it writes 413
// payload_too_large naming the cap and returns true. Otherwise it writes
// nothing and returns false, and the caller answers err its own way. An
// over-cap body is valid input cut short, so a 400 for malformed JSON or a
// failed read would not tell the client to send less.
func BodyTooLarge(w http.ResponseWriter, r *http.Request, err error) bool {
	tooBig, ok := errors.AsType[*http.MaxBytesError](err)
	if !ok {
		return false
	}
	limit := fmt.Sprintf("%d bytes", tooBig.Limit)
	if tooBig.Limit%(1<<20) == 0 {
		limit = fmt.Sprintf("%d MB", tooBig.Limit>>20)
	}
	Error(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
		fmt.Sprintf("The request body is larger than the %s limit. Send a smaller body.", limit))
	return true
}

// bodyRefusalKey is the context key of the *atomic.Bool that
// TrackBodyRefusal adds and WriteBodyError sets to true.
type bodyRefusalKey struct{}

// TrackBodyRefusal returns ctx with a flag that WriteBodyError sets when it
// refuses the request's body, and a function that reads the flag. The
// idempotency middleware watches each request with it. A refused body is
// answered before the handler changes anything, so the middleware does not
// store the refusal under the request's Idempotency-Key.
func TrackBodyRefusal(ctx context.Context) (context.Context, func() bool) {
	refused := new(atomic.Bool)
	return context.WithValue(ctx, bodyRefusalKey{}, refused), refused.Load
}

func decodeBody(r *http.Request, v any, rule decodeRule) error {
	if r.Body == nil {
		if rule.emptyOK {
			return nil
		}
		return &BodyError{Err: io.EOF}
	}
	// Read the one value first, so trailing data after it is refused and
	// the read-only check sees the same bytes the decode does.
	dec := json.NewDecoder(r.Body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) && rule.emptyOK {
			return nil
		}
		return &BodyError{Err: err}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		// Keep a read error, such as the router's cap, so the caller can
		// answer it (BodyTooLarge).
		if err != nil {
			return &BodyError{Err: fmt.Errorf("data after the JSON value: %w", err)}
		}
		return &BodyError{Err: errors.New("data after the JSON value")}
	}
	return decodeValue(raw, v, rule)
}

// DecodeValue decodes one JSON value, already read from a body, into v, such
// as one event of the usage batch. It checks the keys as DecodeStrict does:
// a key that v does not declare with exactly that spelling and case is a
// *BodyError naming it.
func DecodeValue(raw json.RawMessage, v any, opts ...DecodeOption) error {
	return decodeValue(raw, v, ruleOf(opts))
}

func ruleOf(opts []DecodeOption) decodeRule {
	var rule decodeRule
	for _, o := range opts {
		o(&rule)
	}
	return rule
}

func decodeValue(raw json.RawMessage, v any, rule decodeRule) error {
	if string(raw) == "null" && rule.emptyOK {
		return nil
	}
	if len(rule.readOnly) > 0 {
		var top map[string]json.RawMessage
		// Refuse a top-level key named in ReadOnly. A body that is not an
		// object skips this check and fails the decode below.
		if json.Unmarshal(raw, &top) == nil {
			for _, ro := range rule.readOnly {
				for k := range top {
					// Ignore case: encoding/json sets the field from "ID" as
					// well as from "id".
					if strings.EqualFold(k, ro) {
						return &BodyError{Field: k, ReadOnly: true}
					}
				}
			}
		}
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(v); err != nil {
		if key, ok := unknownField(err); ok {
			return &BodyError{Field: key, Err: err}
		}
		return &BodyError{Err: err}
	}
	// Refuse a key that matches its field only in another case, such as
	// {"Email": ...} for email. encoding/json accepts it, but the API
	// reference (api/openapi.yaml) lists one spelling. inexactKey finds it
	// with sigs.k8s.io/json, which matches case exactly. That second decode
	// only finds the key. v keeps the values encoding/json gave it, because
	// sigs.k8s.io/json reads a whole number in an `any` as int64, where
	// encoding/json gives float64.
	if key := inexactKey(raw, v); key != "" {
		return &BodyError{Field: key}
	}
	return nil
}

// inexactKey returns a key in raw, at any depth, that names a field of v's
// type only in another case. raw has already decoded into v, so every key
// matches a field in some case.
func inexactKey(raw json.RawMessage, v any) string {
	fresh := reflect.New(reflect.TypeOf(v).Elem()).Interface()
	strictErrs, err := kjson.UnmarshalStrict(raw, fresh, kjson.DisallowUnknownFields)
	if err != nil || len(strictErrs) == 0 {
		return ""
	}
	var fe kjson.FieldError
	if !errors.As(strictErrs[0], &fe) {
		return ""
	}
	// Return the last key of the field path: Name from items[0].Name. The
	// answer's `param` then names the key alone, as it does for an unknown
	// key (unknownField).
	path := fe.FieldPath()
	return path[strings.LastIndexAny(path, ".]")+1:]
}

// unknownField pulls the key out of encoding/json's `json: unknown field "x"`,
// the only form DisallowUnknownFields reports.
func unknownField(err error) (string, bool) {
	quoted, ok := strings.CutPrefix(err.Error(), "json: unknown field ")
	if !ok {
		return "", false
	}
	key, uerr := strconv.Unquote(quoted)
	if uerr != nil {
		return "", false
	}
	return key, true
}
