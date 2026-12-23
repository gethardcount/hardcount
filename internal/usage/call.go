package usage

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CallEvent is one event of a LiteLLM call. The call holds the customer and
// the meter.
type CallEvent struct {
	Quantity       decimal.Decimal
	Dimensions     map[string]any
	IdempotencyKey string
	// Timestamp nil means the time of the request.
	Timestamp *time.Time
	// ObservedCostMicros is the provider's cost for this event, in
	// micro-dollars. nil means the provider_cost_rates table prices it.
	ObservedCostMicros *int64
}

// CallInput is one LiteLLM call, with one event for each kind of token. The
// input tokens' event must be first and always there:
// PostgresStore.IngestCall depends on it.
type CallInput struct {
	CustomerID string
	MeterID    string
	Events     []CallEvent
}

// CallResult is what writing a call did. A call is written whole or not at
// all, so one of the two counts is 0.
type CallResult struct {
	Inserted     int
	Deduplicated int
	// Unbilled counts the written rows by billing_status (open_period.go).
	Unbilled UnbilledCounts
}

// IngestCall writes a LiteLLM call, or nothing when any of its events is
// already stored. Each event gets the same checks as in Ingest.
func (s *Service) IngestCall(ctx context.Context, tenantID string, in CallInput) (CallResult, error) {
	events := make([]domain.UsageEvent, 0, len(in.Events))
	for _, e := range in.Events {
		input, err := checkInput(ctx, IngestInput{
			CustomerID:         in.CustomerID,
			MeterID:            in.MeterID,
			Quantity:           e.Quantity,
			Dimensions:         e.Dimensions,
			IdempotencyKey:     e.IdempotencyKey,
			Timestamp:          e.Timestamp,
			ObservedCostMicros: e.ObservedCostMicros,
		})
		if err != nil {
			return CallResult{}, err
		}
		ev, err := s.prepare(ctx, input)
		if err != nil {
			return CallResult{}, err
		}
		events = append(events, ev)
	}
	// Read the open period before the write. If it shows the event's period
	// as already invoiced, that invoice was built before this call was stored
	// and cannot have counted it, so after_close is true (open_period.go).
	period, err := s.openPeriodFor(ctx, tenantID, in.CustomerID, periodCacheFrom(ctx))
	if err != nil {
		return CallResult{}, err
	}
	for i := range events {
		s.flag(&events[i], period)
	}
	written, err := s.store.IngestCall(ctx, tenantID, events)
	if err != nil {
		return CallResult{}, err
	}
	if !written {
		return CallResult{Deduplicated: len(events)}, nil
	}
	res := CallResult{Inserted: len(events)}
	recordUsageIngested(len(events))
	for _, ev := range events {
		res.Unbilled.Add(ev.BillingStatus)
		recordUnbilled(ctx, ev, ev.BillingStatus)
	}
	return res, nil
}

// IngestCall inserts a call's events in one transaction. It returns false,
// with nothing written, when any of their keys is already stored.
//
// LiteLLM can send one call twice with its prompt split differently: once
// with the cache tokens in their own events, once with them inside the input.
// Adding only the missing events would bill those tokens twice. So the first
// record stored stays, and the second adds nothing.
//
// The input event is inserted first, and every record of a call has it. So
// two sends at the same time meet on its key, and the second waits for the
// first to finish. In any other order they could each wait for the other.
func (s *PostgresStore) IngestCall(ctx context.Context, tenantID string, events []domain.UsageEvent) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)

	for _, event := range events {
		_, err := ingestOneTx(ctx, tx, tenantID, event)
		if errors.Is(err, errDuplicateKey) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}
