package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"

	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
)

type Service struct {
	store Store
	// clock is real time: the server's clock (SetClock), the one the
	// engine bills by.
	clock clock.Clock
	audit AuditEmitter
	// held keeps usage rows that could not be ingested yet (#1044). Taken
	// from the store when it implements HeldStore (PostgresStore does).
	held HeldStore
	// periods reads the customer's open periods, to answer an event with
	// its billing_status; see SetOpenPeriodReader.
	periods OpenPeriodReader
}

func NewService(store Store) *Service {
	s := &Service{store: store, clock: clock.Real()}
	if h, ok := store.(HeldStore); ok {
		s.held = h
	}
	return s
}

// SetAuditLogger wires in-tx audit emission for BACKFILL. Live ingest stays
// unaudited by design (machine metering; usage_events is the record) — but an
// operator inserting BACKDATED usage is changing what a customer gets billed
// for a period that may already have closed, so that action is recorded.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.audit = a }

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
	// ObservedCostMicros is the provider's OWN reported cost for this one
	// event, in micro-dollars — the ADR-079 D4 fast-follow. When set it wins
	// over rate-table inference and stamps provider_cost_source='observed';
	// when nil the table path is unchanged.
	//
	// The caller must have already applied D4's rule, because this layer
	// cannot re-derive it: only a PER-HALF figure may arrive here
	// (input_cost onto the input event, output_cost onto the output event).
	// A whole-call figure must never reach this field — it would be stamped
	// onto each half and multi-count COGS, which is exactly why phase 1
	// stamped nothing at all.
	ObservedCostMicros *int64 `json:"observed_cost_micros,omitempty"`
}

func (s *Service) Ingest(ctx context.Context, tenantID string, input IngestInput) (domain.UsageEvent, error) {
	return s.ingest(ctx, tenantID, input, domain.UsageOriginAPI)
}

// Backfill ingests a historical usage event. Requires a non-nil timestamp
// strictly in the past; rejects missing / future / equal-to-now values so
// operators can't accidentally double-post a live event through the audit
// path. The row is tagged origin='backfill'.
//
// Billing semantics: backfilled events count toward any period whose
// [start, end) contains the event's timestamp, but only until that period's
// invoice is built (INVOICE_GRACE_PERIOD after its end, ADR-120). A built
// invoice keeps the quantities it copied into its line items, and nothing
// re-aggregates a closed period, so a backfill into one is stored but not
// billed, the same outcome as a late live event (see KNOWN BEHAVIOR in
// prepare), and its 201 says so (billing_status "after_close"). The
// operator bills it with a one-off invoice.
func (s *Service) Backfill(ctx context.Context, tenantID string, input IngestInput) (domain.UsageEvent, error) {
	if input.Timestamp == nil {
		return domain.UsageEvent{}, errs.Required("timestamp")
	}
	// A backfill may be dated up to the request's instant, not after it.
	input, err := checkInput(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	if input.Timestamp.After(s.clock.Now(ctx)) {
		return domain.UsageEvent{}, errs.Invalid("timestamp", "must not be in the future for backfill — use POST /usage-events for real-time ingest")
	}
	return s.ingestAudited(ctx, tenantID, input, domain.UsageOriginBackfill, s.backfillEmission(ctx))
}

// backfillEmission records the operator's backdated insert on the ingest tx.
// action=create + resource_type="usage_event" (frozen vocabulary); the
// metadata carries what makes it billing-relevant: WHICH customer/meter, the
// quantity, and the BACKDATED timestamp (the whole point — it may land in a
// period that has already been invoiced).
func (s *Service) backfillEmission(ctx context.Context) func(tx *sql.Tx, out domain.UsageEvent) error {
	if s.audit == nil {
		return nil
	}
	return func(tx *sql.Tx, out domain.UsageEvent) error {
		return s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:       domain.AuditActionCreate,
			ResourceType: "usage_event",
			ResourceID:   out.ID,
			Metadata: map[string]any{
				"action":      "usage_backfilled",
				"customer_id": out.CustomerID,
				"meter_id":    out.MeterID,
				"quantity":    out.Quantity.String(),
				"event_at":    out.Timestamp.UTC().Format(time.RFC3339),
				"origin":      string(out.Origin),
			},
		})
	}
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

// usageFutureSkew is how far ahead of wall-clock a live usage event timestamp
// may be before it's rejected — absorbs minor client clock drift without
// letting events be parked in a future billing period.
const usageFutureSkew = 5 * time.Minute

// checkInput is checkEvent, plus the customer and the meter the event is
// written for, which read no clock. It returns the input with its quantity as
// it is recorded. The single, batch, backfill and LiteLLM doors' events pass
// here; a held row has no customer or meter yet and passes checkEvent alone
// (heldEvent).
func checkInput(ctx context.Context, input IngestInput) (IngestInput, error) {
	if strings.TrimSpace(input.CustomerID) == "" {
		return input, errs.Required("customer_id")
	}
	if strings.TrimSpace(input.MeterID) == "" {
		return input, errs.Required("meter_id")
	}
	q, err := checkEvent(ctx, input.IdempotencyKey, input.Dimensions, input.Quantity)
	if err != nil {
		return input, err
	}
	input.Quantity = q
	return input, nil
}

// checkEvent is the checks every event passes at every door, held rows too:
// its key, its dimensions and its quantity can be stored, and a negative
// quantity comes from a caller that may send one. It returns the quantity as
// it is recorded. An empty key is each door's to refuse: the HTTP doors
// require one (resolve), and LiteLLM's are never empty (mapper.go).
func checkEvent(ctx context.Context, key string, dims map[string]any, quantity decimal.Decimal) (decimal.Decimal, error) {
	// A longer key could fail its unique index (Postgres caps a btree row near
	// 2.7 KB) on every retry. 255 characters is at most 1,020 bytes.
	if utf8.RuneCountInString(key) > domain.MaxIdempotencyKeyLen {
		return quantity, errs.Invalid("idempotency_key", longKeyMessage)
	}
	if err := CheckNoNUL("idempotency_key", key); err != nil {
		return quantity, err
	}
	if err := validateDimensions(dims); err != nil {
		return quantity, err
	}
	// quantity == 0 stays 0 — PRESENCE semantics (the HTTP doors refuse a
	// missing quantity; parseQuantity).
	// The old code silently coerced it to 1: an integrator emitting
	// zero-usage heartbeats ("request happened, zero tokens billed") was
	// billed one unit per event on sum-aggregated meters — a money bug
	// invisible until the invoice. Count meters count the event row
	// regardless of quantity, so they are unaffected; sum/max meters now
	// honestly contribute nothing. (Stripe parity: meter events carry an
	// explicit value; there is no silent default.) A negative value is a
	// correction, which only some callers may send (below).
	q, err := checkQuantity(quantity)
	if err != nil {
		return quantity, err
	}
	// A correction lowers what the customer is billed, so only a caller that
	// may move money sends one: a dashboard session or a secret key. A
	// usage-only key cannot (ADR-133), nor can a caller of any other kind.
	if c := auth.CallerOf(ctx); q.IsNegative() && !c.IsSession() && c.KeyType != auth.KeyTypeSecret {
		return quantity, errs.Invalid("quantity", "quantity is negative, a correction, which a usage-only key cannot send: send corrections with a secret key")
	}
	return q, nil
}

// checkQuantity refuses a quantity the NUMERIC(38,12) column cannot store
// exactly (domain.QuantityLimits: under 10^26, at most 12 decimal places), and
// returns the value to store. Before B5 the column rounded a 13th decimal
// place away, so the event billed a quantity the caller never sent, and a
// value too large made Postgres reject the INSERT, a 500.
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

func (s *Service) ingest(ctx context.Context, tenantID string, input IngestInput, origin domain.UsageEventOrigin) (domain.UsageEvent, error) {
	input, err := checkInput(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	return s.ingestAudited(ctx, tenantID, input, origin, nil)
}

// ingestAudited is ingest with an optional in-tx audit emission. Only backfill
// supplies one; every live path passes nil (see PostgresStore.IngestAudited).
func (s *Service) ingestAudited(ctx context.Context, tenantID string, input IngestInput, origin domain.UsageEventOrigin, emit func(tx *sql.Tx, out domain.UsageEvent) error) (domain.UsageEvent, error) {
	prepared, err := s.prepare(ctx, tenantID, input, origin)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	// The open periods are read BEFORE the write, the meter's aggregation on
	// the write's transaction after the insert: see open_period.go.
	periods, err := s.openPeriodsFor(ctx, tenantID, prepared.CustomerID, periodCacheFrom(ctx))
	if err != nil {
		return domain.UsageEvent{}, err
	}
	var class Class
	event, err := s.store.IngestAudited(ctx, tenantID, prepared, func(tx *sql.Tx, out domain.UsageEvent) error {
		c, err := s.classifyWritten(ctx, tx, prepared, periods, map[string]MeterBuckets{})
		if err != nil {
			return err
		}
		class = c
		if emit == nil {
			return nil
		}
		return emit(tx, out)
	})
	if err == nil {
		// Count only rows that actually landed. An idempotency-replay errors
		// out of store.Ingest (no new row), so it isn't counted — the metric
		// is true ingest throughput, not request volume. Single and backfill
		// count here; batch and the LiteLLM doors count their own written
		// rows.
		recordUsageIngested(1)
		s.markWritten(ctx, &event, class)
	}
	return event, storeFailure(err)
}

// markWritten sets billing_status on a row the write just inserted and
// records it, when the row has one (open_period.go). A replay never reaches
// here: it is an error out of the store.
func (s *Service) markWritten(ctx context.Context, event *domain.UsageEvent, class Class) {
	event.BillingStatus = s.statusOf(class)
	recordUnbilled(ctx, *event, event.BillingStatus)
}

// lateUsageEvents counts events, other than backfills, whose timestamp is
// more than 24h before their ingest's instant when they arrive, and
// logs a WARN for each. That is all it measures. It is a proxy for "missed
// its invoice": an event one minute after its invoice was built is not
// counted, and a 25h-old event in a period that is still open is. The exact
// per-event signal is billing_status "after_close" and
// hardcount_usage_unbilled_total{reason="after_close"} (open_period.go); a
// per-customer list of those events is deferred (ADR-120). Backfill-origin events are
// excluded: an operator posting history on purpose is not the silent leak
// this counter exists to surface.
var lateUsageEvents *prometheus.CounterVec

func init() {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_usage_late_event_total",
		Help: "Usage events, other than backfills, whose timestamp was more than 24h before the customer's current time when they arrived. An API event is counted when it is checked, before the write; a LiteLLM event after its call is written. Either way a resend counts again. Events left off an invoice are hardcount_usage_unbilled_total{reason=\"after_close\"}.",
	}, []string{"origin"})
	if err := prometheus.DefaultRegisterer.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			lateUsageEvents = are.ExistingCollector.(*prometheus.CounterVec)
		} else {
			panic(err)
		}
	} else {
		lateUsageEvents = c
	}
}

// prepare runs the full per-event validation + timestamp resolution and
// composes the domain row, WITHOUT writing it, then records the event as
// late if it is. Split from ingest so BatchIngest can validate every event
// up front and then hand the whole slice to one store transaction
// (all-or-nothing).
func (s *Service) prepare(ctx context.Context, tenantID string, input IngestInput, origin domain.UsageEventOrigin) (domain.UsageEvent, error) {
	ev, late, err := s.build(ctx, tenantID, input, origin)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	if late {
		recordLate(ctx, ev)
	}
	return ev, nil
}

// recordLate counts and logs one late event (see lateUsageEvents).
func recordLate(ctx context.Context, ev domain.UsageEvent) {
	lateUsageEvents.WithLabelValues(string(ev.Origin)).Inc()
	slog.WarnContext(ctx, "late usage event (>24h past) — may fall in an already-finalized period and go unbilled",
		"customer_id", ev.CustomerID,
		"meter_id", ev.MeterID,
		"timestamp", ev.Timestamp,
		"origin", string(ev.Origin),
	)
}

// build is prepare without recording anything. Its caller has run checkInput
// and runs on the request's instant, so build checks nothing: it resolves the event's timestamp, refuses one in the
// future, composes the row, and reports whether the row is late. A caller
// that builds rows it may not write (IngestCall builds a call's two mappings
// and writes one) records only the rows it wrote.
func (s *Service) build(ctx context.Context, tenantID string, input IngestInput, origin domain.UsageEventOrigin) (domain.UsageEvent, bool, error) {
	// "Now" is the instant ctx carries, the request's; with none, a read of
	// the clock. An event with no timestamp lands at that time, and the
	// future gate below compares against it.
	now := s.clock.Now(ctx)
	ts := now
	if input.Timestamp != nil {
		// Reject future-dated live events (a small clock-skew tolerance keeps
		// legitimate near-now client clocks working). Without this, only
		// Backfill rejected future timestamps and a live POST could park usage
		// in a future billing period. Backfill applies its own stricter
		// past-only gate before reaching here.
		if input.Timestamp.After(now.Add(usageFutureSkew)) {
			return domain.UsageEvent{}, false, errs.Invalid("timestamp", "must not be in the future")
		}
		// Nor before year 1, which Postgres cannot store either: a LiteLLM
		// endTime at or above 9.2e18 seconds converts to such a date on amd64.
		if input.Timestamp.Year() < 1 {
			return domain.UsageEvent{}, false, errs.Invalid("timestamp", "must not be before the year 1")
		}
		ts = input.Timestamp.UTC()
	}

	// KNOWN BEHAVIOR, the late-usage policy (ADR-120). Hardcount accepts an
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
	// The late flag below feeds a counter that is a proxy (see
	// lateUsageEvents), not a report of missed events.
	late := origin != domain.UsageOriginBackfill && ts.Before(now.Add(-24*time.Hour))
	return domain.UsageEvent{
		CustomerID:     input.CustomerID,
		MeterID:        input.MeterID,
		Quantity:       input.Quantity,
		Dimensions:     input.Dimensions,
		IdempotencyKey: input.IdempotencyKey,
		Timestamp:      ts,
		Origin:         origin,
		// Carries the observed cost INTO the INSERT, where it either wins
		// over the rate table or is replaced by the table's figure on
		// RETURNING. Nil leaves the phase-1 behaviour untouched.
		ProviderCostMicros: input.ObservedCostMicros,
	}, late, nil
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

// BatchIngest validates every event, then writes them ALL in one store
// transaction — all-or-nothing. Pre-fix each event committed in its own
// tx: a mid-batch abort (client timeout, dropped connection) left a
// committed prefix, and the standard retry-the-batch response re-ingested
// that prefix. Now either the whole batch lands or none of it does. A
// retry of a batch that did commit is deduped only by the events' keys,
// which the HTTP door requires (#980).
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
			ev, err = s.prepare(ctx, tenantID, checked, domain.UsageOriginAPI)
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

	// The open periods are read BEFORE the write, each meter's aggregation on
	// the write's transaction after the inserts: see open_period.go.
	cache := periodCacheFrom(ctx)
	for _, ev := range prepared {
		if _, err := s.openPeriodsFor(ctx, tenantID, ev.CustomerID, cache); err != nil {
			return BatchResult{}, []error{err}
		}
	}
	classes := make([]Class, len(prepared))
	inserted, deduped, err := s.store.IngestBatch(ctx, tenantID, prepared, func(tx *sql.Tx, inserted []int) error {
		meters := map[string]MeterBuckets{}
		for _, i := range inserted {
			c, err := s.classifyWritten(ctx, tx, prepared[i], cache.periods[prepared[i].CustomerID], meters)
			if err != nil {
				return err
			}
			classes[i] = c
		}
		return nil
	})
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
		status := s.statusOf(classes[i])
		res.Results[i] = BatchEventResult{Status: BatchIngested, BillingStatus: status}
		res.Unbilled.Add(status)
		recordUnbilled(ctx, prepared[i], status)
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
//
// modes maps meter id to the meter's aggregation (sum, count, max, last);
// each by_meter row's Value follows it. A meter missing from modes keeps
// Value = Total (plain sum) and an empty Aggregation, so the caller can
// tell the value was not mode-aware.
func (s *Service) Aggregate(ctx context.Context, filter ListFilter, modes map[string]string) (Aggregate, error) {
	agg, err := s.store.Aggregate(ctx, filter)
	if err != nil {
		return Aggregate{}, err
	}
	agg.ApplyMeterModes(modes)
	return agg, nil
}

func (s *Service) AggregateForBillingPeriod(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) (map[string]decimal.Decimal, error) {
	return s.store.AggregateForBillingPeriod(ctx, tenantID, customerID, meterIDs, from, to)
}

// AggregateDailyBuckets delegates to the store. Exposed on the Service
// so CustomerUsageService can fetch chart data without holding the
// Store directly. See Store interface for contract.
func (s *Service) AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error) {
	return s.store.AggregateDailyBuckets(ctx, tenantID, customerID, meterIDs, from, to)
}

// AggregateClaims rolls one customer's events of one meter in [from, to)
// into one quantity per claim, under the meter's aggregation (see the Store
// contract). An unknown aggregation is refused, never read as a sum: a
// meter's events must not bill under an aggregation the meter does not
// have.
func (s *Service) AggregateClaims(
	ctx context.Context,
	tenantID, customerID, meterID, aggregation string,
	claims []domain.UsageClaim,
	from, to time.Time,
) ([]domain.ClaimedUsage, error) {
	if !domain.ValidAggregation(aggregation) {
		return nil, errs.Invalid("aggregation", fmt.Sprintf("must be one of sum, count, max, last; got %q", aggregation))
	}
	return s.store.AggregateClaims(ctx, tenantID, customerID, meterID, aggregation, claims, from, to)
}
