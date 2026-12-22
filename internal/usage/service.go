package usage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

type Service struct {
	store Store
	// clock is real time: the server's clock (SetClock), the one the
	// engine bills by.
	clock clock.Clock
	// periods reads the customer's open periods, to answer an event with
	// its billing_status; see SetOpenPeriodReader.
	periods OpenPeriodReader
}

func NewService(store Store) *Service {
	return &Service{store: store, clock: clock.Real()}
}

// SetOpenPeriodReader wires the open-period reads that answer an event with
// its billing_status (open_period.go). Optional:
// unwired, nothing is flagged (narrow tests).
func (s *Service) SetOpenPeriodReader(r OpenPeriodReader) { s.periods = r }

// SetClock sets the service's clock: the server's clock, the one the billing
// engine bills by. A read through it returns the instant ctx carries, which on
// a request is the request's; with none, each read reads the clock.
func (s *Service) SetClock(c clock.Clock) { s.clock = c }

// IngestInput is the internal service input — uses resolved internal IDs only.
// The handler is responsible for resolving external identifiers before calling this.
type IngestInput struct {
	CustomerID     string          `json:"customer_id"`
	MeterID        string          `json:"meter_id"`
	Quantity       decimal.Decimal `json:"quantity,omitempty"`
	Dimensions     map[string]any  `json:"dimensions,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Timestamp      *time.Time      `json:"timestamp,omitempty"`
	// ObservedCostMicros is the provider's own cost of this one event's
	// tokens, in micro-dollars. When set, it is the event's provider cost
	// (provider_cost_source 'observed'); when nil, the provider_cost_rates
	// table prices the event.
	//
	// The caller gives the cost of this event's tokens only. For LiteLLM,
	// roleCosts does that: the input event gets input_cost minus the cache
	// reads and writes, the cache_read event cache_read_cost, and so on.
	// This layer cannot tell a whole-call figure from one event's, and a
	// whole-call figure here would be stamped on every event of the call,
	// counting the cost several times.
	ObservedCostMicros *int64 `json:"observed_cost_micros,omitempty"`
}

// MaxDimensionKeys caps the size of the JSONB dimensions map on each
// usage event. Dimensions decide which plan price takes the event (a price
// takes an event whose dimensions include all of its dimension_match);
// bounding the per-event JSONB size protects the GIN index from
// pathological tenants and matches the cap on a price's dimension_match
// (domain.MaxDimensionKeys, 16 labels).
const MaxDimensionKeys = 16

// nulMessage ends the refusal of text holding a NUL character, which a
// Postgres text or jsonb value cannot hold. JSON can carry one ("\u0000"),
// and a write or lookup that fails on it fails on every retry, so the event
// is refused with 422, never a 5xx its client would retry forever.
const nulMessage = `contains a NUL character (\u0000), which cannot be stored`

// CheckNoNUL returns errs.Invalid naming field when value, that field of an
// event, holds a NUL character (nulMessage), and nil otherwise.
func CheckNoNUL(field, value string) error {
	if strings.ContainsRune(value, 0) {
		return errs.Invalid(field, field+" "+nulMessage)
	}
	return nil
}

// usageFutureSkew is how far ahead of the request's instant a live usage
// event timestamp may be before it's rejected — absorbs minor client clock
// drift without letting events be parked in a future billing period.
const usageFutureSkew = 5 * time.Minute

// checkInput is the checks every event passes at every door: it names a
// customer and a meter, its key, dimensions and quantity can be stored, and a
// negative quantity comes from a caller that may send one. It returns the
// input with its quantity as it is recorded, and reads no clock. An empty key
// is each door's to refuse: the HTTP doors require one (resolve), and
// LiteLLM's are never empty (mapper.go).
func checkInput(ctx context.Context, input IngestInput) (IngestInput, error) {
	if strings.TrimSpace(input.CustomerID) == "" {
		return input, errs.Required("customer_id")
	}
	if strings.TrimSpace(input.MeterID) == "" {
		return input, errs.Required("meter_id")
	}
	// A longer key could fail its unique index (Postgres caps a btree row near
	// 2.7 KB) on every retry. 255 characters is at most 1,020 bytes.
	if utf8.RuneCountInString(input.IdempotencyKey) > domain.MaxIdempotencyKeyLen {
		return input, errs.Invalid("idempotency_key", longKeyMessage)
	}
	if err := CheckNoNUL("idempotency_key", input.IdempotencyKey); err != nil {
		return input, err
	}
	if err := validateDimensions(input.Dimensions); err != nil {
		return input, err
	}
	// A quantity of 0 stays 0: an event may record that a request happened
	// with nothing to bill. Turning 0 into 1 would bill one unit for every
	// such event. A missing quantity is refused at the HTTP doors
	// (parseQuantity), so 0 here was sent as 0. A negative value is a
	// correction, which only some callers may send (below).
	q, err := checkQuantity(input.Quantity)
	if err != nil {
		return input, err
	}
	// A correction lowers what the customer is billed, so only a caller that
	// may move money sends one: a dashboard session or a secret key. A
	// usage-only key cannot, nor can a caller of any other kind.
	if c := auth.CallerOf(ctx); q.IsNegative() && !c.IsSession() && c.KeyType != auth.KeyTypeSecret {
		return input, errs.Invalid("quantity", "quantity is negative, a correction, which a usage-only key cannot send: send corrections with a secret key")
	}
	input.Quantity = q
	return input, nil
}

// checkQuantity refuses a quantity the NUMERIC(38,12) column cannot store
// exactly (domain.QuantityLimits: under 10^26, at most 12 decimal places), and
// returns the value to store. Without the check, the column would round a
// 13th decimal place away, billing a quantity the caller never sent, and a
// value too large would fail the INSERT with a 500.
func checkQuantity(q decimal.Decimal) (decimal.Decimal, error) {
	return domain.CheckDecimal("quantity", q, domain.QuantityLimits)
}

// validateDimensions enforces the v1 dimension contract: at most
// MaxDimensionKeys keys, scalar values only (string, number, bool, nil).
// Object/array values are rejected — Postgres `@>` would still match
// them, but a price's dimension_match holds string values only, so a
// nested value could never be priced (revisit if a design partner needs
// it).
func validateDimensions(dims map[string]any) error {
	if len(dims) > MaxDimensionKeys {
		return errs.Invalid("dimensions", fmt.Sprintf("at most %d keys (got %d)", MaxDimensionKeys, len(dims)))
	}
	for k, v := range dims {
		if strings.ContainsRune(k, 0) {
			return errs.Invalid("dimensions", fmt.Sprintf("dimensions key %q %s", k, nulMessage))
		}
		if s, _ := v.(string); strings.ContainsRune(s, 0) {
			return errs.Invalid("dimensions", fmt.Sprintf("dimensions key %q has a value that %s", k, nulMessage))
		}
		switch v.(type) {
		case nil, string, bool, float64, float32, int, int32, int64:
			// Scalar — fine.
		default:
			return errs.Invalid("dimensions", fmt.Sprintf("key %q value must be a scalar (string/number/bool), got %T", k, v))
		}
	}
	return nil
}

// Ingest checks one event and writes it, with the billing_status it finds. The
// event's timestamp may be any past time.
func (s *Service) Ingest(ctx context.Context, tenantID string, input IngestInput) (domain.UsageEvent, error) {
	input, err := checkInput(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	prepared, err := s.prepare(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	// Read the open period before the write. A period the read shows as
	// already invoiced was invoiced before this event existed, so no invoice
	// counted it: that is what makes after_close true (open_period.go).
	period, err := s.openPeriodFor(ctx, tenantID, prepared.CustomerID, periodCacheFrom(ctx))
	if err != nil {
		return domain.UsageEvent{}, err
	}
	s.flag(&prepared, period)
	event, err := s.store.Ingest(ctx, tenantID, prepared)
	if err == nil {
		// Count only rows that actually landed. An idempotency-replay errors
		// out of store.Ingest (no new row), so it isn't counted — the metric
		// is true ingest throughput, not request volume. The batch and
		// LiteLLM doors count their own written rows.
		recordUsageIngested(1)
		recordUnbilled(ctx, event, event.BillingStatus)
	}
	return event, storeFailure(err)
}

// prepare composes the event's row without writing it. It resolves the
// event's timestamp, and refuses one more than usageFutureSkew after the
// request's instant or before the year 1. Its caller has run checkInput.
// It is split from Ingest so BatchIngest can prepare every event first and
// then write them all in one store transaction.
func (s *Service) prepare(ctx context.Context, input IngestInput) (domain.UsageEvent, error) {
	// "Now" is the instant ctx carries, the request's; with none, a read of
	// the clock. An event with no timestamp lands at that time, and the
	// future gate below compares against it.
	now := s.clock.Now(ctx)
	ts := now
	if input.Timestamp != nil {
		// Refuse a future-dated event, which would park usage in a future
		// billing period. The small tolerance keeps a client whose clock runs
		// a little ahead working.
		if input.Timestamp.After(now.Add(usageFutureSkew)) {
			return domain.UsageEvent{}, errs.Invalid("timestamp", "must not be in the future")
		}
		// Nor before year 1, which Postgres cannot store either: a LiteLLM
		// endTime at or above 9.2e18 seconds converts to such a date on amd64.
		if input.Timestamp.Year() < 1 {
			return domain.UsageEvent{}, errs.Invalid("timestamp", "must not be before the year 1")
		}
		ts = input.Timestamp.UTC()
	}

	// Late usage. Hardcount accepts an
	// event with any past timestamp; there is no lower bound. The event
	// counts toward the period its timestamp falls in, and the billing run
	// builds that period's invoice INVOICE_GRACE_PERIOD (default 1h) after
	// the period ends, so an event that arrives within the grace is billed.
	// Once the invoice is built it does not change and nothing
	// re-aggregates the period: a later event for it is stored but billed
	// on no invoice, now or later. The operator bills it with a one-off
	// invoice. Hardcount does not refuse late events (refusing would break
	// retries and stream pipelines) and does not move them onto a later
	// invoice; it flags them (billing_status "after_close", open_period.go).
	return domain.UsageEvent{
		CustomerID:     input.CustomerID,
		MeterID:        input.MeterID,
		Quantity:       input.Quantity,
		Dimensions:     input.Dimensions,
		IdempotencyKey: input.IdempotencyKey,
		Timestamp:      ts,
		// Carries the provider's own cost into the INSERT, where it wins
		// over the provider_cost_rates table. Nil leaves the table to price
		// the event.
		ProviderCostMicros: input.ObservedCostMicros,
	}, nil
}

// BatchResult is what one batch wrote.
type BatchResult struct {
	// Inserted counts rows newly written.
	Inserted int
	// Deduplicated counts rows already stored under the same key.
	Deduplicated int
	// Results is each event's result, in request order.
	Results []BatchEventResult
	// Unbilled counts the written rows by billing_status (open_period.go).
	Unbilled UnbilledCounts
}

// The results of one batch event.
const (
	BatchIngested     = "ingested"
	BatchDeduplicated = "deduplicated"
)

// BatchEventResult is what a batch did with one event: wrote it
// ("ingested") or found it already stored under its key ("deduplicated").
// BillingStatus is set only on a row the batch wrote, when it has one: a
// deduplicated row was answered when it was first written.
type BatchEventResult struct {
	Status        string `json:"status"`
	BillingStatus string `json:"billing_status,omitempty"`
}

// BatchIngest checks every event, then writes them all in one store
// transaction, so a batch cut off part-way (a client timeout, a dropped
// connection) leaves no part of itself behind. A resend of a batch that did
// commit, and lost its response, is deduplicated only by the events' keys,
// which the HTTP door requires on every event.
//
// Validation failures are collected for EVERY failing index (a bare
// "quantity too large" across a 500-event batch was undebuggable) and
// abort before any write. The events share the instant ctx carries, the
// request's; with none, each event's build reads the clock. Idempotency
// replays count as deduplicated — success, not failure — matching the
// LiteLLM door. A failed open-period read aborts before any write too, and a
// failed meter read or a failed write rolls the batch back; each comes back
// as storeUnavailable, 503 at the door.
func (s *Service) BatchIngest(ctx context.Context, tenantID string, events []IngestInput) (BatchResult, []error) {
	prepared := make([]domain.UsageEvent, 0, len(events))
	var batchErrs []error
	for i, input := range events {
		var ev domain.UsageEvent
		checked, err := checkInput(ctx, input)
		if err == nil {
			ev, err = s.prepare(ctx, checked)
		}
		if err != nil {
			batchErrs = append(batchErrs, fmt.Errorf("event[%d]: %w", i, err))
			continue
		}
		prepared = append(prepared, ev)
	}
	if len(batchErrs) > 0 {
		return BatchResult{}, batchErrs
	}

	// Read the open period before the write. A period the read shows as
	// already invoiced was invoiced before this event existed, so no invoice
	// counted it: that is what makes after_close true (open_period.go).
	cache := periodCacheFrom(ctx)
	for i := range prepared {
		period, err := s.openPeriodFor(ctx, tenantID, prepared[i].CustomerID, cache)
		if err != nil {
			return BatchResult{}, []error{err}
		}
		s.flag(&prepared[i], period)
	}
	inserted, deduped, err := s.store.IngestBatch(ctx, tenantID, prepared)
	if err != nil {
		return BatchResult{}, []error{storeFailure(err)}
	}
	res := BatchResult{Inserted: len(inserted), Deduplicated: deduped, Results: make([]BatchEventResult, len(prepared))}
	for i := range res.Results {
		res.Results[i].Status = BatchDeduplicated
	}
	if res.Inserted > 0 {
		recordUsageIngested(res.Inserted)
	}
	// Only rows this batch inserted: a row deduplicated against an earlier
	// write was flagged, or not, when that write happened.
	for _, i := range inserted {
		ev := prepared[i]
		res.Results[i] = BatchEventResult{Status: BatchIngested, BillingStatus: ev.BillingStatus}
		res.Unbilled.Add(ev.BillingStatus)
		recordUnbilled(ctx, ev, ev.BillingStatus)
	}
	return res, nil
}

// storeFailure returns err, an error from the write, as storeUnavailable
// unless it is nil or a verdict on an event: a refusal of Hardcount's own
// (errs.ErrValidation), a customer or meter it did not find (errs.ErrNotFound),
// or an idempotency key already stored (errDuplicateKey). Any other error is
// the store's, such as no connection before the deadline, a dropped
// connection, a deadlock or a failed commit. The write is one transaction, so
// the doors answer 503 and the client sends the same events again. The
// LiteLLM door draws the same line (litellm.Handler.persist).
func storeFailure(err error) error {
	if err == nil || errors.Is(err, errs.ErrValidation) || errors.Is(err, errs.ErrNotFound) ||
		errors.Is(err, errDuplicateKey) || errors.Is(err, errs.ErrUnavailable) {
		return err
	}
	return storeUnavailable("write", err)
}

// GetByIdempotencyKey fetches the event a replayed key originally wrote —
// backs the public door's replay-as-success response (200 + original row
// + Idempotent-Replayed header instead of a bare 409).
func (s *Service) GetByIdempotencyKey(ctx context.Context, tenantID, key string) (domain.UsageEvent, error) {
	return s.store.GetByIdempotencyKey(ctx, tenantID, key)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.UsageEvent, int, error) {
	return s.store.List(ctx, filter)
}

// Aggregate returns server-side totals + per-meter breakdown matching the
// filter. Used by GET /v1/usage-events/aggregate so the /usage dashboard's
// stat cards reflect filtered totals rather than a reduce over the current
// page of paginated events. Limit/Offset on the filter are intentionally
// ignored — the whole point is the unbounded total.
func (s *Service) Aggregate(ctx context.Context, filter ListFilter) (Aggregate, error) {
	return s.store.Aggregate(ctx, filter)
}

// AggregateDailyBuckets delegates to the store. Exposed on the Service
// so CustomerUsageService can fetch chart data without holding the
// Store directly. See Store interface for contract.
func (s *Service) AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error) {
	return s.store.AggregateDailyBuckets(ctx, tenantID, customerID, meterIDs, from, to)
}

// AggregateClaims sums one customer's events of one meter in [from, to) into
// one quantity per claim (see the Store contract).
func (s *Service) AggregateClaims(
	ctx context.Context,
	tenantID, customerID, meterID string,
	claims []domain.UsageClaim,
	from, to time.Time,
) ([]domain.ClaimedUsage, error) {
	return s.store.AggregateClaims(ctx, tenantID, customerID, meterID, claims, from, to)
}
