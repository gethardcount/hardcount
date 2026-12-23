package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/api/timefilter"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/logging"
)

// CustomerResolver finds a customer by external ID.
type CustomerResolver interface {
	GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error)
}

// MeterResolver finds a meter by event name.
type MeterResolver interface {
	GetMeterByEventName(ctx context.Context, tenantID, eventName string) (domain.Meter, error)
}

type Handler struct {
	svc       *Service
	customers CustomerResolver
	meters    MeterResolver
}

func NewHandler(svc *Service, customers CustomerResolver, meters MeterResolver) *Handler {
	return &Handler{svc: svc, customers: customers, meters: meters}
}

// Routes returns the routes under /v1/usage-events. The API's route table
// holds each one's permission.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.ingest)
	r.Post("/batch", h.batchIngest)
	r.Get("/", h.list)
	r.Get("/aggregate", h.aggregate)
	return r
}

// APIEvent is one event as a client sends it, naming the customer and the
// meter by the client's own names.
//
// Quantity is kept raw, so a bad value is a 422 that names the field, not a
// 400 for the whole body.
//
// Properties is the old name of Dimensions. It is read only to refuse an
// event that still uses it: stored without its labels, the event could be
// billed at the wrong price. null and {} count as absent.
type APIEvent struct {
	ExternalCustomerID string           `json:"external_customer_id"`
	EventName          string           `json:"event_name"`
	Quantity           json.RawMessage  `json:"quantity,omitempty"`
	Dimensions         map[string]any   `json:"dimensions,omitempty"`
	IdempotencyKey     string           `json:"idempotency_key,omitempty"`
	Timestamp          *json.RawMessage `json:"timestamp,omitempty"`
	Properties         json.RawMessage  `json:"properties,omitempty"`
}

// hasProperties reports whether raw holds anything but null or {}. A client
// made from the old spec may send either for a field it does not use.
func hasProperties(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) != nil || len(obj) > 0
}

// parseQuantity reads the quantity: a JSON number, or a string that holds
// one. It is required. checkQuantity checks its size.
func parseQuantity(raw json.RawMessage) (decimal.Decimal, error) {
	q, ok, err := domain.ParseDecimal("quantity", raw)
	if err != nil {
		return decimal.Decimal{}, err
	}
	if !ok {
		return decimal.Decimal{}, errs.Required("quantity")
	}
	return q, nil
}

// resolveCache remembers the customers and meters found during one request.
// Each lookup is a transaction of its own, and most batches are one
// customer's, so a batch of 1,000 would repeat it 1,000 times.
//
// Never keep one longer than a request: it would go on returning a customer
// or meter that has since been deleted or changed.
type resolveCache struct {
	customers map[string]string // external customer id -> internal id
	meters    map[string]string // event name -> meter id
}

func newResolveCache() *resolveCache {
	return &resolveCache{
		customers: make(map[string]string),
		meters:    make(map[string]string),
	}
}

// These four methods do nothing on a nil cache, so a single event needs no
// cache.
func (c *resolveCache) customer(key string) (string, bool) {
	if c == nil {
		return "", false
	}
	id, ok := c.customers[key]
	return id, ok
}

func (c *resolveCache) putCustomer(key, id string) {
	if c != nil {
		c.customers[key] = id
	}
}

func (c *resolveCache) meter(key string) (string, bool) {
	if c == nil {
		return "", false
	}
	id, ok := c.meters[key]
	return id, ok
}

func (c *resolveCache) putMeter(key, id string) {
	if c != nil {
		c.meters[key] = id
	}
}

var longKeyMessage = fmt.Sprintf("idempotency_key is longer than %d characters", domain.MaxIdempotencyKeyLen)

// missingKeyMessage refuses an event with no idempotency_key. It says to
// reuse the key on a retry: a client that sent a new one each time would
// still count the event twice.
const missingKeyMessage = "idempotency_key is required — give each event its own key and send the same key when you retry that event"

// resolve turns a client's event into an IngestInput: it checks the fields
// and finds the customer and the meter. cache may be nil.
func (h *Handler) resolve(ctx context.Context, tenantID string, evt APIEvent, cache *resolveCache) (IngestInput, error) {
	extCust := strings.TrimSpace(evt.ExternalCustomerID)
	eventName := strings.TrimSpace(evt.EventName)

	if extCust == "" {
		return IngestInput{}, errs.Required("external_customer_id")
	}
	if eventName == "" {
		return IngestInput{}, errs.Required("event_name")
	}
	// Postgres refuses a NUL character, so these lookups would fail on every
	// retry.
	if err := CheckNoNUL("external_customer_id", extCust); err != nil {
		return IngestInput{}, err
	}
	if err := CheckNoNUL("event_name", eventName); err != nil {
		return IngestInput{}, err
	}
	// Require a key. Without one, a client that missed the answer and sent
	// the event again would be billed twice. Check before the lookups, which
	// can fail for other reasons. Keep the key as sent, not trimmed: an event
	// already stored must keep matching. checkInput checks its length and
	// characters.
	if strings.TrimSpace(evt.IdempotencyKey) == "" {
		return IngestInput{}, errs.Invalid("idempotency_key", missingKeyMessage)
	}

	if hasProperties(evt.Properties) {
		return IngestInput{}, errs.Invalid("properties", "properties was renamed dimensions; send the event's dimensions as dimensions")
	}
	quantity, err := parseQuantity(evt.Quantity)
	if err != nil {
		return IngestInput{}, err
	}

	custID, ok := cache.customer(extCust)
	if !ok {
		cust, err := h.customers.GetByExternalID(ctx, tenantID, extCust)
		if err != nil {
			// Only errs.ErrNotFound means there is no such customer. Any
			// other error means the database did not answer, and "not found"
			// would tell the client to stop retrying usage that was never
			// stored.
			if !errors.Is(err, errs.ErrNotFound) {
				return IngestInput{}, storeUnavailable("customer lookup", err)
			}
			return IngestInput{}, errs.Invalid("external_customer_id", fmt.Sprintf("customer %q not found", extCust))
		}
		custID = cust.ID
		cache.putCustomer(extCust, custID)
	}

	meterID, ok := cache.meter(eventName)
	if !ok {
		meter, err := h.meters.GetMeterByEventName(ctx, tenantID, eventName)
		if err != nil {
			if !errors.Is(err, errs.ErrNotFound) {
				return IngestInput{}, storeUnavailable("meter lookup", err)
			}
			return IngestInput{}, errs.Invalid("event_name", fmt.Sprintf("meter %q not found", eventName))
		}
		meterID = meter.ID
		cache.putMeter(eventName, meterID)
	}

	input := IngestInput{
		CustomerID:     custID,
		MeterID:        meterID,
		Quantity:       quantity,
		Dimensions:     evt.Dimensions,
		IdempotencyKey: evt.IdempotencyKey,
	}

	if evt.Timestamp != nil {
		// Refuse a timestamp that cannot be read. Using the current time
		// instead could bill the event in the wrong period.
		var ts any
		if err := json.Unmarshal(*evt.Timestamp, &ts); err != nil {
			return IngestInput{}, errs.Invalid("timestamp", "must be an RFC3339 string, e.g. 2026-05-31T12:00:00Z")
		}
		tsStr, ok := ts.(string)
		if !ok {
			return IngestInput{}, errs.Invalid("timestamp", "must be an RFC3339 string, e.g. 2026-05-31T12:00:00Z")
		}
		parsed, err := parseTimestamp(tsStr)
		if err != nil {
			return IngestInput{}, errs.Invalid("timestamp", "must be an RFC3339 string, e.g. 2026-05-31T12:00:00Z")
		}
		input.Timestamp = &parsed
	}

	return input, nil
}

func (h *Handler) ingest(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var evt APIEvent
	if !respond.DecodeStrict(w, r, &evt) {
		return
	}

	input, err := h.resolve(r.Context(), tenantID, evt, nil)
	if err != nil {
		respond.FromError(w, r, err, "usage_event")
		return
	}

	event, err := h.svc.Ingest(r.Context(), tenantID, input)
	if err != nil {
		h.respondIngestError(w, r, tenantID, input.IdempotencyKey, err)
		return
	}

	respond.JSON(w, r, http.StatusCreated, event)
}

// ingestUnavailableMessage is the message of the 503. Usually nothing was
// written, but a commit whose answer was lost may have stored the events. So
// it promises only that a retry with the same keys stores each event once.
const ingestUnavailableMessage = "usage store temporarily unavailable — retry the request with the same idempotency keys; each event is recorded once"

// storeUnavailable wraps a database error from step into a 503
// ingest_unavailable with Retry-After. err is logged and never sent to the
// client.
func storeUnavailable(step string, err error) error {
	return errs.Unavailable("ingest_unavailable", ingestUnavailableMessage, fmt.Errorf("%s: %w", step, err))
}

// respondIngestError answers a failed ingest. An event already stored under
// its key is a success: 200 with the stored event and the Idempotent-Replayed
// header, so a client that sends an event again sees that it arrived.
func (h *Handler) respondIngestError(w http.ResponseWriter, r *http.Request, tenantID, idempotencyKey string, err error) {
	if errors.Is(err, errDuplicateKey) && idempotencyKey != "" {
		if original, gerr := h.svc.GetByIdempotencyKey(r.Context(), tenantID, idempotencyKey); gerr == nil {
			w.Header().Set("Idempotent-Replayed", "true")
			respond.JSON(w, r, http.StatusOK, original)
			return
		}
	}
	respond.FromError(w, r, err, "usage_event")
}

// parseListFilter reads the filters the list and the totals share:
// customer_id, meter_id, from and to. An empty value counts as absent. A date
// it cannot read is an error: ignoring it would show all-time totals as if
// they were filtered.
func parseListFilter(r *http.Request) (ListFilter, error) {
	q := r.URL.Query()
	filter := ListFilter{
		TenantID:   auth.TenantID(r.Context()),
		CustomerID: q.Get("customer_id"),
		MeterID:    q.Get("meter_id"),
	}
	from, to, err := timefilter.ParseRange(r, "from", "to")
	if err != nil {
		return ListFilter{}, err
	}
	if !from.IsZero() {
		filter.From = &from
	}
	if !to.IsZero() {
		filter.To = &to
	}
	return filter, nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	filter, err := parseListFilter(r)
	if err != nil {
		respond.FromError(w, r, err, "usage_event")
		return
	}
	filter.Limit, filter.Offset = page.Limit, page.Offset
	dims, err := parseDimensionsParam(r.URL.Query().Get("dimensions"))
	if err != nil {
		// Refuse a filter that cannot be read. Ignoring it would show
		// unfiltered events as filtered.
		respond.Validation(w, r, err.Error())
		return
	}
	filter.Dimensions = dims
	events, total, err := h.svc.List(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "list usage events", "error", err)
		return
	}
	if events == nil {
		events = []domain.UsageEvent{}
	}

	respond.List(w, r, events, total)
}

// aggregate answers GET /v1/usage-events/aggregate: totals over every event
// the list's filters match, not one page of them.
func (h *Handler) aggregate(w http.ResponseWriter, r *http.Request) {
	filter, err := parseListFilter(r)
	if err != nil {
		respond.FromError(w, r, err, "usage_event")
		return
	}
	dims, err := parseDimensionsParam(r.URL.Query().Get("dimensions"))
	if err != nil {
		respond.Validation(w, r, err.Error())
		return
	}
	filter.Dimensions = dims
	// tz is the time zone whose days the daily series uses. Refuse an unknown
	// name, or a typo would quietly show UTC days.
	if tz := r.URL.Query().Get("tz"); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil || tz == "Local" {
			respond.Validation(w, r, fmt.Sprintf("tz: unknown time zone %q (use an IANA name such as Europe/Berlin)", tz))
			return
		}
		filter.DayLoc = loc
	}

	agg, err := h.svc.Aggregate(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "aggregate usage events", "error", err)
		return
	}
	respond.JSON(w, r, http.StatusOK, agg)
}

// batchIngest stores a batch of events, all or none (Service.BatchIngest). A
// batch that was stored but lost its answer is safe to send again, because
// every event has a key: the events are counted as deduplicated, which is a
// success.
func (h *Handler) batchIngest(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var raws []json.RawMessage
	if err := respond.DecodeBody(r, &raws); err != nil {
		// The body is over the size limit, not malformed: tell the client to
		// send smaller batches.
		if maxErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
			respond.Error(w, r, http.StatusRequestEntityTooLarge, "batch_too_large",
				fmt.Sprintf("request body exceeds %d bytes — send smaller batches", maxErr.Limit))
			return
		}
		// Not valid JSON, such as a key sent twice or invalid UTF-8.
		if be, ok := errors.AsType[*respond.BodyError](err); ok && be.Malformed {
			respond.WriteBodyError(w, r, err)
			return
		}
		respond.BadRequest(w, r, "expected JSON array of events")
		return
	}

	if len(raws) == 0 {
		respond.BadRequest(w, r, "at least one event is required")
		return
	}
	if len(raws) > 1000 {
		respond.BadRequest(w, r, "maximum 1000 events per batch")
		return
	}
	// Decode the events one by one, so an unknown field is reported with its
	// event's index in errors[]. A value of the wrong JSON type refuses the
	// whole body.
	events := make([]APIEvent, len(raws))
	keyErrs := make([]error, len(raws))
	for i, raw := range raws {
		if err := respond.DecodeValue(raw, &events[i]); err != nil {
			if be, ok := errors.AsType[*respond.BodyError](err); ok && (be.Field != "" || be.Null) {
				keyErrs[i] = err
				continue
			}
			respond.BadRequest(w, r, "expected JSON array of events")
			return
		}
	}

	// Collect the errors of every event, not only the first, so the client
	// can fix them all at once.
	var inputs []IngestInput
	var resolveErrs []string
	cache := newResolveCache()
	for i, evt := range events {
		if keyErrs[i] != nil {
			resolveErrs = append(resolveErrs, fmt.Sprintf("event[%d]: %s", i, keyErrs[i].Error()))
			continue
		}
		input, err := h.resolve(r.Context(), tenantID, evt, cache)
		if err != nil {
			// The database did not answer. That is not this event's fault, so
			// refuse the whole batch with a 503, and stop: the other events
			// would wait on it too.
			if errors.Is(err, errs.ErrUnavailable) {
				respond.FromError(w, r, err, "usage_event")
				return
			}
			resolveErrs = append(resolveErrs, fmt.Sprintf("event[%d]: %s", i, err.Error()))
			continue
		}
		inputs = append(inputs, input)
	}
	if len(resolveErrs) > 0 {
		respondBatchRejected(w, r, resolveErrs, len(events))
		return
	}

	res, ingestErrs := h.svc.BatchIngest(r.Context(), tenantID, inputs)

	if len(ingestErrs) > 0 {
		// The same for the write: a 503, and the keys make a retry safe.
		for _, e := range ingestErrs {
			if errors.Is(e, errs.ErrUnavailable) {
				respond.FromError(w, r, e, "usage_event")
				return
			}
		}
		errStrings := make([]string, len(ingestErrs))
		for i, e := range ingestErrs {
			errStrings[i] = e.Error()
		}
		respondBatchRejected(w, r, errStrings, len(events))
		return
	}

	respond.JSON(w, r, http.StatusCreated, BatchResponse{
		Ingested:       res.Inserted,
		Deduplicated:   res.Deduplicated,
		Total:          len(events),
		UnbilledCounts: res.Unbilled,
		Results:        res.Results,
	})
}

// BatchResponse is the 201 of a batch. Results has one entry for each event,
// in the order sent. UnbilledCounts counts the stored events that no invoice
// will bill as things stand (open_period.go).
type BatchResponse struct {
	Ingested     int `json:"ingested"`
	Deduplicated int `json:"deduplicated"`
	Total        int `json:"total"`
	UnbilledCounts
	Results []BatchEventResult `json:"results"`
}

// respondBatchRejected answers 422 for a batch that was not stored, with
// every refused event in errors[] ("event[i]: reason").
func respondBatchRejected(w http.ResponseWriter, r *http.Request, errStrings []string, total int) {
	respond.ErrorWith(w, r, http.StatusUnprocessableEntity, "batch_rejected",
		"batch rejected — nothing was ingested; fix the listed events and retry the whole batch",
		map[string]any{"errors": errStrings, "ingested": 0, "total": total})
}

// ParseDimensionsParam is parseDimensionsParam for the CSV export, which
// takes the same filter.
func ParseDimensionsParam(raw string) (map[string]any, error) { return parseDimensionsParam(raw) }

// parseDimensionsParam reads the dimensions filter: key=value pairs separated
// by commas, such as "model=gpt-4o,token_type=input". A value that is a JSON
// number or boolean is read as one, because events store them so. A pair it
// cannot read is an error, never ignored.
func parseDimensionsParam(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	dims := make(map[string]any)
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("dimension filter %q must be key=value (e.g. model=gpt-4o)", pair)
		}
		var typed any = v
		var lit any
		if err := json.Unmarshal([]byte(v), &lit); err == nil {
			switch lit.(type) {
			case bool, float64:
				typed = lit
			}
		}
		dims[k] = typed
	}
	if len(dims) == 0 {
		return nil, nil
	}
	return dims, nil
}

func parseTimestamp(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp format: %s", s)
}
