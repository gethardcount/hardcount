package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/usage"
)

// CustomerLookup finds a customer by the external id a call names.
// *customer.PostgresStore implements it.
type CustomerLookup interface {
	GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error)
}

// MeterLookup finds a meter by its event name, here always EventNameTokens.
// *pricing.Service implements it.
type MeterLookup interface {
	GetMeterByEventName(ctx context.Context, tenantID, key string) (domain.Meter, error)
}

// Ingester writes one call's events, all of them or, when the call is already
// stored, none. *usage.Service implements it.
type Ingester interface {
	IngestCall(ctx context.Context, tenantID string, in usage.CallInput) (usage.CallResult, error)
}

// Handler serves POST /v1/integrations/litellm/spend. The proxy sends an API
// key that may write usage (usage:ingest).
type Handler struct {
	customers CustomerLookup
	meters    MeterLookup
	ingester  Ingester
}

// New returns the handler. It needs all three dependencies.
func New(customers CustomerLookup, meters MeterLookup, ingester Ingester) *Handler {
	return &Handler{
		customers: customers,
		meters:    meters,
		ingester:  ingester,
	}
}

// Routes returns the routes under /v1/integrations/litellm. The caller must
// mount it behind API key auth, which sets the tenant.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/spend", h.spend)
	return r
}

// SpendResponse is the answer to POST /spend.
//
// Accepted and Deduplicated count events: newly stored, and already stored by
// an earlier send. A resend is a success but not new usage, so the two are
// kept apart.
//
// Skipped counts calls that bill nothing (SkipReason). CacheHits is how many
// of those LiteLLM answered from its own cache, for comparing with LiteLLM's
// spend, which counts them as $0.
//
// UnbilledCounts counts the accepted events that no invoice is expected to
// bill, by billing_status.
type SpendResponse struct {
	Accepted     int `json:"accepted"`
	Deduplicated int `json:"deduplicated"`
	Skipped      int `json:"skipped"`
	CacheHits    int `json:"cache_hits"`
	usage.UnbilledCounts
	Errors []SpendRowError `json:"errors,omitempty"`
}

// SpendRowError is one call Hardcount refused and did not store: its customer
// or the tokens meter does not exist, or the record is not valid. It sits
// inside a 200, so the rest of the batch is kept. LiteLLM never resends a
// batch after a 4xx, which would lose the other calls. After a 5xx it may
// resend the batch, and this call would fail again each time.
type SpendRowError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// spend stores a batch of LiteLLM call records. decodeBody lists the body
// shapes it takes.
//
// It answers 200 once every call has a result: stored, already stored,
// skipped, or refused in errors[]. One bad call never fails the batch.
//
// It answers 503 and stops when the database cannot be reached or cannot
// commit. LiteLLM 1.84.0 and later may then send the batch again, if
// max_retries is set; 1.83.9 does not, and loses it. A 200 would always lose
// it. Sending it all again is safe: calls stored before the stop are found by
// their idempotency keys and counted as deduplicated.
func (h *Handler) spend(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	body, err := decodeBody(r)
	if err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			// The body is over the size limit, not malformed: tell the
			// operator to send smaller batches.
			respond.Error(w, r, http.StatusRequestEntityTooLarge, "batch_too_large",
				fmt.Sprintf("the request body is over the %d MB limit, so the batch was not saved — send fewer records per batch (LiteLLM: lower DEFAULT_BATCH_SIZE)", tooBig.Limit>>20))
		case errors.Is(err, errEmptyBody):
			respond.BadRequest(w, r, "empty body")
		case errors.Is(err, errEventsWrapper):
			respond.BadRequest(w, r, `the body wraps its records in "events", which this endpoint does not take; the batch was not saved. Send the records as a JSON array`)
		default:
			// Name the bad record's line, so the operator can find it in what
			// the proxy sent. Nothing of the batch was saved.
			var bad *recordError
			if errors.As(err, &bad) {
				respond.BadRequest(w, r, fmt.Sprintf("invalid JSON body at line %d (record %d); the batch was not saved", bad.line, bad.record))
				return
			}
			respond.BadRequest(w, r, "invalid JSON body")
		}
		return
	}

	resp := SpendResponse{Errors: []SpendRowError{}}
	// Read each customer's open billing period once for the whole request.
	ctx := usage.WithPeriodCache(r.Context())

	for _, payload := range body {
		m, err := MapPayload(payload)
		if err != nil {
			logRefused(ctx, payload, err)
			resp.Errors = append(resp.Errors, SpendRowError{ID: payload.ID, Error: err.Error()})
			continue
		}
		if m.Skip == SkipCacheHit {
			resp.CacheHits++
		}
		if len(m.Events) == 0 {
			// This call bills nothing (SkipReason). Count it, so the operator
			// can match the batch against LiteLLM's log.
			resp.Skipped++
			continue
		}
		res, err := h.persist(ctx, tenantID, m)
		switch {
		case err == nil:
			resp.Accepted += res.Inserted
			resp.UnbilledCounts = resp.Plus(res.Unbilled)
			// Events of a call that was already stored: a success, not new
			// usage.
			resp.Deduplicated += res.Deduplicated
		case errors.Is(err, errs.ErrUnavailable):
			// The database is unavailable: stop, so LiteLLM sends the batch
			// again. This error is logged; the client gets a message that
			// names no cause.
			respond.FromError(w, r, fmt.Errorf("batch aborted after %d accepted and %d deduplicated: %w", resp.Accepted, resp.Deduplicated, err), "usage_event")
			return
		default:
			logRefused(ctx, payload, err)
			resp.Errors = append(resp.Errors, SpendRowError{ID: payload.ID, Error: err.Error()})
		}
	}

	respond.JSON(w, r, http.StatusOK, resp)
}

// unknownError refuses a call whose customer or meter does not exist. reason
// is its label in refusedCalls.
type unknownError struct{ reason, message string }

func (e *unknownError) Error() string { return e.message }

// persist looks up the call's customer and meter, then writes all its events
// in one transaction. The events of a call share one customer and one meter.
//
// Its error is either about this call or about the database, and spend treats
// the two differently. An unknown customer or meter, or a validation failure,
// refuses this call only. Anything else is errs.ErrUnavailable, which stops
// the batch.
func (h *Handler) persist(ctx context.Context, tenantID string, m Mapping) (usage.CallResult, error) {
	first := m.Events[0]
	cust, err := h.customers.GetByExternalID(ctx, tenantID, first.ExternalCustomerID)
	if errors.Is(err, errs.ErrNotFound) {
		return usage.CallResult{}, &unknownError{refusedCustomerNotFound, fmt.Sprintf("customer %q not found", first.ExternalCustomerID)}
	}
	if err != nil {
		return usage.CallResult{}, storeUnavailable("customer lookup", err)
	}
	meter, err := h.meters.GetMeterByEventName(ctx, tenantID, first.EventName)
	if errors.Is(err, errs.ErrNotFound) {
		return usage.CallResult{}, &unknownError{refusedMeterNotFound, fmt.Sprintf("meter %q not found", first.EventName)}
	}
	if err != nil {
		return usage.CallResult{}, storeUnavailable("meter lookup", err)
	}

	res, err := h.ingester.IngestCall(ctx, tenantID, usage.CallInput{
		CustomerID: cust.ID,
		MeterID:    meter.ID,
		Events:     callEvents(m.Events),
	})
	// Refuse only this call when its data is wrong: a 503 would make LiteLLM
	// resend the batch for nothing. Decide by the error's kind, not its code,
	// because a database error may carry a code too.
	if err != nil && !errors.Is(err, errs.ErrValidation) && !errors.Is(err, errs.ErrNotFound) {
		return usage.CallResult{}, storeUnavailable("ingest", err)
	}
	return res, err
}

// logRefused counts and logs a call refused inside a 200. LiteLLM never sends
// it again and Hardcount stores nothing of it. So the log line holds what an
// operator needs to send the call by hand once the cause is fixed
// (docs/ops/runbook/litellm-spend-gap.md). It holds no prompt or answer text.
func logRefused(ctx context.Context, p StandardLoggingPayload, err error) {
	reason := refusedInvalid
	var unknown *unknownError
	switch {
	case errors.As(err, &unknown):
		reason = unknown.reason
	case errors.Is(err, ErrMissingUser):
		reason = refusedNoCustomer
	}
	refusedCalls.WithLabelValues(reason).Inc()

	attrs := []any{
		"reason", reason, "error", err.Error(),
		"external_customer_id", p.callerID(), "litellm_id", p.ID, "call_type", p.CallType,
		"model", p.Model, "custom_llm_provider", p.CustomLLMProvider,
		"team_id", p.Metadata["team_id"], "request_tags", p.Metadata["request_tags"],
	}
	if at := p.callTime(); at != nil {
		attrs = append(attrs, "ended_at", *at)
	}
	if u := p.tokenUsage(); u != nil {
		attrs = append(attrs, "prompt_tokens", u.PromptTokens, "completion_tokens", u.CompletionTokens,
			"cache_read_tokens", u.cachedReadTokens(), "cache_write_tokens", u.cacheWriteTokens())
		if d := u.PromptTokensDetails; d != nil && d.CacheCreationTokenDetails != nil {
			for _, l := range d.CacheCreationTokenDetails.lifetimes() {
				if l.n != nil {
					attrs = append(attrs, l.tokenType+"_tokens", *l.n)
				}
			}
		}
	}
	slog.WarnContext(ctx, "litellm: refused a call; it is not stored and not billed (hardcount_litellm_refused_calls_total)", attrs...)
}

// callEvents converts the events for usage.Service, which takes the customer
// and meter once for the call.
func callEvents(in []ExternalIngest) []usage.CallEvent {
	if in == nil {
		return nil
	}
	out := make([]usage.CallEvent, 0, len(in))
	for _, e := range in {
		out = append(out, usage.CallEvent{
			Quantity:           e.Quantity,
			Dimensions:         e.Dimensions,
			IdempotencyKey:     e.IdempotencyKey,
			Timestamp:          e.Timestamp,
			ObservedCostMicros: e.ObservedCostMicros,
		})
	}
	return out
}

// spendUnavailableMessage is what the client reads in spend's 503.
const spendUnavailableMessage = "usage store temporarily unavailable — retry the whole batch; rows already recorded replay as deduplicated"

// storeUnavailable wraps a database error from step so that spend stops the
// batch and answers 503 ingest_unavailable with Retry-After. err is logged
// and never sent to the client.
func storeUnavailable(step string, err error) error {
	return errs.Unavailable("ingest_unavailable", spendUnavailableMessage, fmt.Errorf("%s: %w", step, err))
}

// MaxBodyBytes is the largest body POST /v1/integrations/litellm/spend takes:
// 32 MiB, where other routes take 1 MB (limitRequestBody in api/router.go).
//
// LiteLLM sends up to 512 records in a batch, each 7 to 9 KB for a short
// prompt and more for a long one, so a normal batch is about 4 MB. A batch
// over the limit is lost, because LiteLLM does not resend after a 4xx. 32 MiB
// leaves room for 512 records of 64 KB, and still arrives within the server's
// 30 s ReadTimeout on a 100 Mbit/s link.
//
// A large body does not need as much memory: decodeBody reads one record at a
// time and keeps only the fields the adapter uses, not the prompts and
// answers.
const MaxBodyBytes = 32 << 20

// errEmptyBody is decodeBody's error for a request with no body.
var errEmptyBody = errors.New("empty body")

// errEventsWrapper is decodeBody's error for an object with an "events" key.
// LiteLLM never sends one. Read as a record, it would have no tokens and be
// skipped with a 200, and the calls inside it would be lost.
var errEventsWrapper = errors.New(`records wrapped in "events"`)

// decodeBody reads the records from the request body. It takes LiteLLM's
// three log formats:
//   - json_array, the default: [record, record, ...];
//   - ndjson: records one after another;
//   - single: one record.
//
// It reads one record at a time, so the body is never held whole. On any
// error it returns no records, so nothing of a body that cannot be read to
// its end is stored. The error is a *recordError for a bad record, and an
// *http.MaxBytesError for a body over the size limit.
func decodeBody(r *http.Request) ([]StandardLoggingPayload, error) {
	defer func() { _ = r.Body.Close() }()

	lines := &lineCounter{r: r.Body}
	first, err := firstNonSpace(lines)
	if errors.Is(err, io.EOF) {
		return nil, errEmptyBody
	}
	if err != nil {
		return nil, err
	}
	// Give the decoder the byte already read, then the rest of the body.
	d := &bodyDecoder{lines: lines, start: lines.read - 1, dec: json.NewDecoder(io.MultiReader(bytes.NewReader([]byte{first}), lines))}
	if first == '[' {
		return d.array()
	}
	return d.objects()
}

// bodyDecoder reads the records of a body one at a time and can tell which
// line a bad one is on.
type bodyDecoder struct {
	lines *lineCounter
	start int64 // the body offset of the decoder's first byte
	dec   *json.Decoder
}

// array reads a JSON array of records. If the body ends before the closing ],
// the error names the record that would have come next.
func (d *bodyDecoder) array() ([]StandardLoggingPayload, error) {
	if _, err := d.dec.Token(); err != nil { // the opening [
		return nil, err
	}
	batch := []StandardLoggingPayload{}
	for record := 1; d.dec.More(); record++ {
		var p StandardLoggingPayload
		if err := d.dec.Decode(&p); err != nil {
			return nil, d.recordFailed(record, err)
		}
		batch = append(batch, p)
	}
	if _, err := d.dec.Token(); err != nil { // the closing ]
		return nil, err
	}
	if err := expectEnd(d.dec); err != nil {
		return nil, err
	}
	return batch, nil
}

// objects reads JSON objects one after another until the body ends.
func (d *bodyDecoder) objects() ([]StandardLoggingPayload, error) {
	batch := []StandardLoggingPayload{}
	for record := 1; ; record++ {
		var obj struct {
			StandardLoggingPayload
			Events json.RawMessage `json:"events"`
		}
		if err := d.dec.Decode(&obj); err != nil {
			return nil, d.recordFailed(record, err)
		}
		if obj.Events != nil {
			return nil, errEventsWrapper
		}
		batch = append(batch, obj.StandardLoggingPayload)
		if !d.dec.More() {
			break
		}
	}
	// More is false at the end of the body and also before a stray ] or }.
	// expectEnd tells the two apart.
	if err := expectEnd(d.dec); err != nil {
		return nil, err
	}
	return batch, nil
}

// recordError is a record decodeBody could not read: its place in the body,
// from 1, and the line the fault is on.
type recordError struct {
	record, line int
	err          error
}

func (e *recordError) Error() string {
	return fmt.Sprintf("record %d, line %d: %v", e.record, e.line, e.err)
}

func (e *recordError) Unwrap() error { return e.err }

// recordFailed adds the record's number and line to its decode error. An
// *http.MaxBytesError is returned as it is, for the handler's 413.
//
// The line depends on the fault:
//   - a syntax error: the line of the bad byte;
//   - a body that ends too early: the last line. Go may report this as a
//     syntax error at the body's last byte;
//   - valid JSON that does not fit a record, such as a number for the id: the
//     line the record ends on.
//
// The decoder reads ahead, so newlines in its buffer that are past the fault
// are not counted.
func (d *bodyDecoder) recordFailed(record int, err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return err
	}
	rest, _ := io.ReadAll(d.dec.Buffered())
	decoded := d.lines.newlines - bytes.Count(rest, newline)
	upto := 0
	var syntax *json.SyntaxError
	switch {
	case errors.As(err, &syntax):
		// The position of the bad byte in rest.
		at := d.start + syntax.Offset - 1 - (d.lines.read - int64(len(rest)))
		if d.lines.eof && at == int64(len(rest))-1 {
			upto = len(rest) // the body's last byte: placed at the body's end
		} else if at >= 0 && at <= int64(len(rest)) {
			upto = int(at) // the bytes before the offending one
		}
	case errors.Is(err, io.ErrUnexpectedEOF):
		upto = len(rest)
	}
	return &recordError{record: record, line: 1 + decoded + bytes.Count(rest[:upto], newline), err: err}
}

var newline = []byte{'\n'}

// lineCounter counts the bytes and newlines read through it, and notes when
// the body has ended.
type lineCounter struct {
	r        io.Reader
	read     int64
	newlines int
	eof      bool
}

func (c *lineCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	c.newlines += bytes.Count(p[:n], newline)
	if errors.Is(err, io.EOF) {
		c.eof = true
	}
	return n, err
}

// expectEnd returns an error if anything but whitespace is left in the body.
func expectEnd(dec *json.Decoder) error {
	_, err := dec.Token()
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("trailing data after the JSON value")
	default:
		return err
	}
}

// firstNonSpace reads up to the first byte that is not JSON whitespace and
// returns it. It reads one byte at a time, so it takes nothing past that
// byte.
func firstNonSpace(r io.Reader) (byte, error) {
	var b [1]byte
	for {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, err
		}
		switch b[0] {
		case ' ', '\t', '\n', '\r':
			continue
		}
		return b[0], nil
	}
}
