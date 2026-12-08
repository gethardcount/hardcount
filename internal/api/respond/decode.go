package respond

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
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

// BodyError says why DecodeBody refused a body. Field names the refused key
// for an unknown key, a read-only key and a key sent twice, and is empty
// otherwise.
type BodyError struct {
	Field     string
	ReadOnly  bool
	Duplicate bool // Field is sent twice in one object
	Malformed bool // not one whole JSON value; true for Duplicate too
	Null      bool // the whole body is null
	Err       error
}

func (e *BodyError) Error() string {
	switch {
	case e.ReadOnly:
		return fmt.Sprintf("%s is set by the server and cannot be sent", e.Field)
	case e.Duplicate:
		return fmt.Sprintf("duplicate key %q", e.Field)
	case e.Null:
		return "must be a JSON object, not null"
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
//   - anything but one JSON value in valid UTF-8: 400 "invalid JSON body";
//   - a key sent twice in one object: 400 with param set to the key;
//   - a body that is null, unless EmptyBodyOK: 400;
//   - a body over the size cap the router sets with http.MaxBytesReader:
//     413 payload_too_large;
//   - a key, at any depth, that matches no field of v's type exactly, case
//     included: 422 with param set to the key;
//   - a top-level key named in ReadOnly: 422 with param set to the key;
//   - on a route that takes no body (NoBody), a body with any key: 422.
//
// encoding/json drops unknown keys without a word. Without these checks, a
// misspelled `description` would create a plan with none and a 201, and a
// PATCH with a misspelled field would answer 200 and change nothing.
//
// Every request body Hardcount defines is decoded this way. The exceptions
// are the Stripe webhook and the LiteLLM callback, whose senders add fields
// when they like.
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
// body over the router's cap (BodyTooLarge), a 400 naming a key sent twice,
// a 422 naming the field for a refused key, otherwise a 400 "invalid JSON
// body". It marks the request as refused for TrackBodyRefusal.
func WriteBodyError(w http.ResponseWriter, r *http.Request, err error) {
	markBodyRefused(r)
	if BodyTooLarge(w, r, err) {
		return
	}
	be, ok := errors.AsType[*BodyError](err)
	switch {
	case ok && be.Duplicate:
		writeError(w, r, http.StatusBadRequest, "invalid_request", be.Field, be.Error())
	case ok && be.Null:
		BadRequest(w, r, "the body "+be.Error())
	case ok && be.Field != "":
		ValidationField(w, r, be.Field, be.Error())
	default:
		BadRequest(w, r, "invalid JSON body")
	}
}

// RefuseBody writes a 400 invalid_request naming field, for a value in the
// body that the handler refuses before it changes anything. It marks the
// request as refused for TrackBodyRefusal, as WriteBodyError does, so the
// client can send the corrected body under the same Idempotency-Key.
func RefuseBody(w http.ResponseWriter, r *http.Request, field, message string) {
	markBodyRefused(r)
	writeError(w, r, http.StatusBadRequest, "invalid_request", field, message)
}

// markBodyRefused sets the flag TrackBodyRefusal added to r's context.
func markBodyRefused(r *http.Request) {
	if refused, ok := r.Context().Value(bodyRefusalKey{}).(*atomic.Bool); ok {
		refused.Store(true)
	}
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
	var raw []byte
	if r.Body != nil {
		var err error
		if raw, err = io.ReadAll(r.Body); err != nil {
			// Keep the read error, such as the router's cap, so the caller can
			// answer it (BodyTooLarge).
			return &BodyError{Err: err}
		}
	}
	return decodeValue(raw, v, rule)
}

// DecodeValue decodes one JSON value, already read from a body, into v, such
// as one event of the usage batch. It checks the keys as DecodeStrict does:
// a key that v does not declare with exactly that spelling and case is a
// *BodyError naming it.
func DecodeValue(raw []byte, v any, opts ...DecodeOption) error {
	return decodeValue(raw, v, ruleOf(opts))
}

func ruleOf(opts []DecodeOption) decodeRule {
	var rule decodeRule
	for _, o := range opts {
		o(&rule)
	}
	return rule
}

// decodeValue checks that raw is one JSON value (oneValue), then decodes it
// into v with json/v2, which refuses a key that matches no field exactly,
// case included. A null for a field sets it to its zero value.
func decodeValue(raw []byte, v any, rule decodeRule) error {
	t := bytes.Trim(raw, " \t\r\n")
	if rule.emptyOK && (len(t) == 0 || string(t) == "null") {
		return nil
	}
	if err := oneValue(raw); err != nil {
		return err
	}
	// A null body would set all of v to zero: over a stored value, as the
	// settings save decodes, every setting.
	if string(t) == "null" {
		return &BodyError{Null: true}
	}
	if len(rule.readOnly) > 0 {
		var top map[string]jsontext.Value
		// Refuse a top-level key named in ReadOnly. A body that is not an
		// object skips this check and fails the decode below.
		if json.Unmarshal(raw, &top) == nil {
			for _, ro := range rule.readOnly {
				if _, ok := top[ro]; ok {
					return &BodyError{Field: ro, ReadOnly: true}
				}
			}
		}
	}
	err := json.Unmarshal(raw, v, json.RejectUnknownMembers(true))
	if err == nil {
		return nil
	}
	// The key is the last token of the error's JSON Pointer: price from
	// /items/0/price.
	if se, ok := errors.AsType[*json.SemanticError](err); ok && errors.Is(err, json.ErrUnknownName) {
		return &BodyError{Field: se.JSONPointer.LastToken(), Err: err}
	}
	return &BodyError{Err: err}
}

// oneValue checks that raw is one JSON value, whole, before it is decoded.
// json/v2 reports a fault where it meets it, so an unknown key ahead of a
// syntax error or trailing data would be named instead of the 400. A key
// sent twice is found here too, and named.
func oneValue(raw []byte) error {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	_, err := dec.ReadValue()
	if err == nil {
		if _, err = dec.ReadToken(); errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			err = errors.New("data after the JSON value")
		}
	}
	if se, ok := errors.AsType[*jsontext.SyntacticError](err); ok && errors.Is(err, jsontext.ErrDuplicateName) {
		return &BodyError{Field: se.JSONPointer.LastToken(), Duplicate: true, Malformed: true, Err: err}
	}
	return &BodyError{Malformed: true, Err: err}
}
