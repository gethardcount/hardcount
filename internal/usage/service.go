// Package usage stores usage events, adds them up, and answers what a customer
// used and what it cost.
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
	// clock is the server's clock, the one billing uses (SetClock).
	clock clock.Clock
	// periods reads the customer's open period, for the event's
	// billing_status (SetOpenPeriodReader).
	periods OpenPeriodReader
}

func NewService(store Store) *Service {
	return &Service{store: store, clock: clock.Real()}
}

// SetOpenPeriodReader sets the reader that billing_status needs. Without one,
// as in some tests, no event gets a status.
func (s *Service) SetOpenPeriodReader(r OpenPeriodReader) { s.periods = r }

// SetClock sets the clock. It must be the one the billing engine uses. During
// a request it returns the request's time, not a new reading.
func (s *Service) SetClock(c clock.Clock) { s.clock = c }

// IngestInput is one event to store, with the customer and meter already
// found.
type IngestInput struct {
	CustomerID     string          `json:"customer_id"`
	MeterID        string          `json:"meter_id"`
	Quantity       decimal.Decimal `json:"quantity,omitempty"`
	Dimensions     map[string]any  `json:"dimensions,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Timestamp      *time.Time      `json:"timestamp,omitempty"`
	// ObservedCostMicros is the provider's cost for this event, in
	// micro-dollars. nil means the provider_cost_rates table prices it. It
	// must be this event's cost only, not the whole call's: the same amount
	// on each event of a call would count the cost several times.
	ObservedCostMicros *int64 `json:"observed_cost_micros,omitempty"`
}

// MaxDimensionKeys is the most labels an event may have. It keeps the index
// on them small, and equals the most a price can match on
// (domain.MaxDimensionKeys).
const MaxDimensionKeys = 16

// nulMessage refuses text with a NUL character. JSON can carry one, but
// Postgres cannot store it, so without this check the write would fail on
// every retry.
const nulMessage = `contains a NUL character (\u0000), which cannot be stored`

// CheckNoNUL returns an error that names field when value holds a NUL
// character.
func CheckNoNUL(field, value string) error {
	if strings.ContainsRune(value, 0) {
		return errs.Invalid(field, field+" "+nulMessage)
	}
	return nil
}

// usageFutureSkew is how far in the future an event's timestamp may be. It
// allows for a client whose clock runs a little ahead.
const usageFutureSkew = 5 * time.Minute

// checkInput makes the checks every event gets, however it arrives: customer
// and meter, key, labels, quantity, and whether this caller may send a
// negative one. It returns the input with the quantity to store. It accepts
// an empty key: resolve refuses one from the API, and the LiteLLM mapper
// always makes one.
func checkInput(ctx context.Context, input IngestInput) (IngestInput, error) {
	if strings.TrimSpace(input.CustomerID) == "" {
		return input, errs.Required("customer_id")
	}
	if strings.TrimSpace(input.MeterID) == "" {
		return input, errs.Required("meter_id")
	}
	// Postgres limits an index entry to about 2.7 KB, so a very long key
	// would fail on every retry.
	if utf8.RuneCountInString(input.IdempotencyKey) > domain.MaxIdempotencyKeyLen {
		return input, errs.Invalid("idempotency_key", longKeyMessage)
	}
	if err := CheckNoNUL("idempotency_key", input.IdempotencyKey); err != nil {
		return input, err
	}
	if err := validateDimensions(input.Dimensions); err != nil {
		return input, err
	}
	// Keep a quantity of 0: an event may record a request with nothing to
	// bill.
	q, err := checkQuantity(input.Quantity)
	if err != nil {
		return input, err
	}
	// A negative quantity is a correction, which lowers the bill. So only a
	// caller that may move money can send one: a dashboard session or a
	// secret key.
	if c := auth.CallerOf(ctx); q.IsNegative() && !c.IsSession() && c.KeyType != auth.KeyTypeSecret {
		return input, errs.Invalid("quantity", "quantity is negative, a correction, which a usage-only key cannot send: send corrections with a secret key")
	}
	input.Quantity = q
	return input, nil
}

// checkQuantity refuses a quantity the column cannot store exactly: 10^26 or
// more, or over 12 decimal places (domain.QuantityLimits). Postgres would
// round the extra places away and bill a quantity nobody sent.
func checkQuantity(q decimal.Decimal) (decimal.Decimal, error) {
	return domain.CheckDecimal("quantity", q, domain.QuantityLimits)
}

// validateDimensions checks an event's labels: at most MaxDimensionKeys, each
// a string, number, boolean or null. A price matches on string values only,
// so a list or an object could never be priced.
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
		default:
			return errs.Invalid("dimensions", fmt.Sprintf("key %q value must be a scalar (string/number/bool), got %T", k, v))
		}
	}
	return nil
}

// Ingest checks one event and stores it with its billing_status. The
// timestamp may be any time in the past.
func (s *Service) Ingest(ctx context.Context, tenantID string, input IngestInput) (domain.UsageEvent, error) {
	input, err := checkInput(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	prepared, err := s.prepare(ctx, input)
	if err != nil {
		return domain.UsageEvent{}, err
	}
	// Read the open period before the write: after_close depends on that order
	// (open_period.go).
	period, err := s.openPeriodFor(ctx, tenantID, prepared.CustomerID, periodCacheFrom(ctx))
	if err != nil {
		return domain.UsageEvent{}, err
	}
	s.flag(&prepared, period)
	event, err := s.store.Ingest(ctx, tenantID, prepared)
	if err == nil {
		// Count only an event that was stored now, not one that was already
		// there.
		recordUsageIngested(1)
		recordUnbilled(ctx, event)
	}
	return event, storeFailure(err)
}

// prepare builds the event to store and checks its timestamp. The caller runs
// checkInput first. It writes nothing, so BatchIngest can prepare every event
// before it writes any.
func (s *Service) prepare(ctx context.Context, input IngestInput) (domain.UsageEvent, error) {
	// The time of the request, which an event without a timestamp gets.
	now := s.clock.Now(ctx)
	ts := now
	if input.Timestamp != nil {
		// Refuse a timestamp in the future: it would put the usage in a later
		// billing period.
		if input.Timestamp.After(now.Add(usageFutureSkew)) {
			return domain.UsageEvent{}, errs.Invalid("timestamp", "must not be in the future")
		}
		// Postgres cannot store a date before year 1. A huge LiteLLM endTime
		// can turn into one.
		if input.Timestamp.Year() < 1 {
			return domain.UsageEvent{}, errs.Invalid("timestamp", "must not be before the year 1")
		}
		ts = input.Timestamp.UTC()
	}

	// A late event is accepted, however old: refusing it would break clients
	// that retry. It is billed if its period's invoice is not built yet,
	// which happens INVOICE_GRACE_PERIOD (1h by default) after the period
	// ends. After that no invoice bills it, and its billing_status is
	// after_close. The seller can bill it with a one-off invoice.
	return domain.UsageEvent{
		CustomerID:         input.CustomerID,
		MeterID:            input.MeterID,
		Quantity:           input.Quantity,
		Dimensions:         input.Dimensions,
		IdempotencyKey:     input.IdempotencyKey,
		Timestamp:          ts,
		ProviderCostMicros: input.ObservedCostMicros,
	}, nil
}

// BatchResult is what one batch wrote.
type BatchResult struct {
	// Inserted counts rows newly written.
	Inserted int
	// Deduplicated counts rows already stored under the same key.
	Deduplicated int
	// Results has one entry for each event, in the order sent.
	Results []BatchEventResult
	// Unbilled counts the written rows by billing_status (open_period.go).
	Unbilled UnbilledCounts
}

// The results of one batch event.
const (
	BatchIngested     = "ingested"
	BatchDeduplicated = "deduplicated"
)

// BatchEventResult is what a batch did with one event: stored it ("ingested")
// or found it already stored ("deduplicated"). Only a stored event has a
// BillingStatus here.
type BatchEventResult struct {
	Status        string `json:"status"`
	BillingStatus string `json:"billing_status,omitempty"`
}

// BatchIngest checks every event, then stores them all in one transaction, or
// none. An event already stored under its key counts as deduplicated, not as
// an error.
//
// If any event fails its checks, it returns the errors of all that do and
// writes nothing. If the database fails, it returns one errs.ErrUnavailable.
// That may be a commit whose answer was lost, so the client must send the
// same keys again.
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

	// Read the open period before the write: after_close depends on that order
	// (open_period.go).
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
	// Report a status only for events stored now. The others got theirs when
	// they were first stored.
	for _, i := range inserted {
		ev := prepared[i]
		res.Results[i] = BatchEventResult{Status: BatchIngested, BillingStatus: ev.BillingStatus}
		res.Unbilled.Add(ev.BillingStatus)
		recordUnbilled(ctx, ev)
	}
	return res, nil
}

// storeFailure turns a database error from the write into
// errs.ErrUnavailable, so the client gets a 503 and sends the events again.
// An error about an event itself is returned as it is: not valid, not found,
// or already stored.
func storeFailure(err error) error {
	if err == nil || errors.Is(err, errs.ErrValidation) || errors.Is(err, errs.ErrNotFound) ||
		errors.Is(err, errDuplicateKey) || errors.Is(err, errs.ErrUnavailable) {
		return err
	}
	return StoreUnavailable(ingestUnavailableMessage, "write", err)
}

// GetByIdempotencyKey returns the event stored under key.
func (s *Service) GetByIdempotencyKey(ctx context.Context, tenantID, key string) (domain.UsageEvent, error) {
	return s.store.GetByIdempotencyKey(ctx, tenantID, key)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.UsageEvent, int, error) {
	return s.store.List(ctx, filter)
}

// Aggregate returns totals over every event the filter matches. It ignores
// Limit and Offset.
func (s *Service) Aggregate(ctx context.Context, filter ListFilter) (Aggregate, error) {
	return s.store.Aggregate(ctx, filter)
}

// AggregateDailyBuckets is the store's (Store).
func (s *Service) AggregateDailyBuckets(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) ([]DailyBucketRow, error) {
	return s.store.AggregateDailyBuckets(ctx, tenantID, customerID, meterIDs, from, to)
}

// AggregateClaims is the store's (Store).
func (s *Service) AggregateClaims(
	ctx context.Context,
	tenantID, customerID, meterID string,
	claims []domain.UsageClaim,
	from, to time.Time,
) ([]domain.ClaimedUsage, error) {
	return s.store.AggregateClaims(ctx, tenantID, customerID, meterID, claims, from, to)
}
