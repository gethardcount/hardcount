package usage

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CallEvent is one usage row of a LiteLLM call. The customer and meter are
// the call's.
type CallEvent struct {
	Quantity       decimal.Decimal
	Dimensions     map[string]any
	IdempotencyKey string
	// Timestamp nil means the instant ctx carries (the request's), as for
	// Ingest.
	Timestamp *time.Time
	// ObservedCostMicros is the provider's own cost of this row's tokens;
	// nil leaves the provider_cost_rates table to price the row.
	ObservedCostMicros *int64
}

// CallInput is one LiteLLM call: up to five rows, one per kind of token. The
// first is the input row, which every record of the call has
// (PostgresStore.IngestCall says why).
type CallInput struct {
	CustomerID string
	MeterID    string
	Events     []CallEvent
}

// CallResult reports what writing one call did. A call is written whole or
// was already stored, so one of the two counts is 0.
type CallResult struct {
	Inserted     int
	Deduplicated int
	// Unbilled counts the written rows by billing_status (open_period.go).
	Unbilled UnbilledCounts
}

// IngestCall writes one LiteLLM call whole, or nothing of it when any of its
// keys is already stored. Each row gets Ingest's checks and timestamp rules.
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
		ev, err := s.prepare(ctx, tenantID, input, domain.UsageOriginAPI)
		if err != nil {
			return CallResult{}, err
		}
		events = append(events, ev)
	}
	// Read the open period before the write. A period the read shows as
	// already invoiced was invoiced before this call was stored, so no
	// invoice counted it: that is what makes after_close true (open_period.go).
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

// IngestCall inserts a call's rows in one transaction, and reports false
// with nothing written when any of their keys is already stored.
//
// LiteLLM can send one call twice with its prompt split differently: once
// with its cache tokens apart, once with them inside the input. Adding only
// the missing rows would bill those tokens twice, so the first record stored
// stays and the second adds nothing.
//
// The rows are inserted in the order given, the input row first. Every
// record of a call has that row, so two sends at once meet on its key: the
// second waits for the first to commit or roll back. They never wait for
// each other.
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
