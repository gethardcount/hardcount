package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Held usage.
//
// The LiteLLM callback must answer 200 for a row whose customer or meter
// does not exist, or LiteLLM resends the whole batch forever. A 200 alone
// would lose the row, so it is held: kept unbilled in usage_held_events
// with the idempotency key it would have had, shown to the operator, and
// released into usage_events at most once when the operator says so, or
// discarded.

// HoldInput is one usage row the caller could not ingest.
type HoldInput struct {
	Source             string
	ExternalCustomerID string
	EventName          string
	Quantity           decimal.Decimal
	Dimensions         map[string]any
	IdempotencyKey     string
	// EventAt is the row's own time. Nil means the time Hardcount received it.
	EventAt            *time.Time
	ObservedCostMicros *int64
	Reason             domain.HeldUsageReason
}

// ErrHoldUnavailable is returned by HoldCall when the service has no held
// store wired. Callers treat it like any store failure.
var ErrHoldUnavailable = errors.New("usage: held store not wired")

var heldUsageEvents *prometheus.CounterVec

func init() {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_usage_held_events_total",
		Help: "Usage rows held because their customer or meter did not exist (LiteLLM callback). Counted once per new held row; a resend of a held row is not counted.",
	}, []string{"reason"})
	if err := prometheus.DefaultRegisterer.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			heldUsageEvents = are.ExistingCollector.(*prometheus.CounterVec)
		} else {
			panic(err)
		}
	} else {
		heldUsageEvents = c
	}
	// Each reason starts at 0: a series born at 1 has no earlier sample, so
	// increase() would miss the first held row after a restart.
	for _, r := range []domain.HeldUsageReason{domain.HeldReasonCustomerNotFound, domain.HeldReasonMeterNotFound} {
		heldUsageEvents.WithLabelValues(string(r))
	}
}

// heldEvent checks one row to hold and builds it, at now, the call's time.
// A row the checks refuse could never be released, so it is refused now. It
// passes checkEvent, as an event written at once does.
func heldEvent(ctx context.Context, in HoldInput, now time.Time) (domain.HeldUsageEvent, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// A row without a key cannot be released safely: a resend would
		// bill it twice.
		return domain.HeldUsageEvent{}, errs.Invalid("idempotency_key", missingKeyMessage)
	}
	if strings.TrimSpace(in.ExternalCustomerID) == "" {
		return domain.HeldUsageEvent{}, errs.Required("external_customer_id")
	}
	if strings.TrimSpace(in.EventName) == "" {
		return domain.HeldUsageEvent{}, errs.Required("event_name")
	}
	switch in.Reason {
	case domain.HeldReasonCustomerNotFound, domain.HeldReasonMeterNotFound:
	default:
		return domain.HeldUsageEvent{}, errs.Invalid("reason", "unknown hold reason")
	}
	// The same checks as an event, so a held row can always be released.
	quantity, err := checkEvent(ctx, in.IdempotencyKey, in.Dimensions, in.Quantity)
	if err != nil {
		return domain.HeldUsageEvent{}, err
	}
	at := now
	if in.EventAt != nil {
		if in.EventAt.After(now.Add(usageFutureSkew)) {
			return domain.HeldUsageEvent{}, errs.Invalid("timestamp", "must not be in the future")
		}
		if in.EventAt.Year() < 1 {
			return domain.HeldUsageEvent{}, errs.Invalid("timestamp", "must not be before the year 1")
		}
		at = in.EventAt.UTC()
	}
	source := in.Source
	if source == "" {
		source = domain.HeldUsageSourceLiteLLM
	}
	return domain.HeldUsageEvent{
		Source:             source,
		ExternalCustomerID: in.ExternalCustomerID,
		EventName:          in.EventName,
		Quantity:           quantity,
		Dimensions:         in.Dimensions,
		IdempotencyKey:     in.IdempotencyKey,
		EventAt:            at,
		ObservedCostMicros: in.ObservedCostMicros,
		Reason:             in.Reason,
	}, nil
}

// ListHeld returns the rows still held, grouped, with totals.
func (s *Service) ListHeld(ctx context.Context, tenantID string) (HeldSummary, error) {
	if s.held == nil {
		return HeldSummary{Groups: []HeldUsageGroup{}}, nil
	}
	return s.held.ListHeldSummary(ctx, tenantID)
}

// HeldFor returns the event names and row count still held for one external
// customer id.
func (s *Service) HeldFor(ctx context.Context, tenantID, externalCustomerID string) ([]string, int, error) {
	if s.held == nil {
		return nil, 0, ErrHoldUnavailable
	}
	return s.held.HeldFor(ctx, tenantID, externalCustomerID)
}

// ReleaseInput names the held rows to release and the customer they go to.
type ReleaseInput struct {
	ExternalCustomerID string
	CustomerID         string
	// MeterIDs maps event name to meter id for every meter that exists.
	MeterIDs map[string]string
}

// ReleaseResult is the response of POST /v1/usage-events/held/release. Its
// counts are what Hardcount found when the release wrote the rows, as for an
// ingest's billing_status (open_period.go): not a promise. The invoice is the
// final answer.
type ReleaseResult struct {
	CustomerID string `json:"customer_id"`
	// Released counts rows newly written to usage_events.
	Released int `json:"released"`
	// Deduplicated counts rows usage_events already had under the same key
	// (LiteLLM resent the call after the customer existed), and LiteLLM
	// cache-write rows whose call usage_events already bills with the writes
	// inside its input row. Marked released, not written again.
	Deduplicated int `json:"deduplicated"`
	// StillHeld counts rows for this external id left held that a release
	// cannot take yet: their meter does not exist, or their time is after
	// the release request's instant.
	StillHeld int `json:"still_held"`
	// MoreToRelease counts rows left held only because one release takes at
	// most 5,000 rows. Release again to take them.
	MoreToRelease int `json:"more_to_release"`
	// The four counts below are not the four billing statuses
	// (countReleased): InOpenPeriod also counts rows Hardcount does not
	// check, and OutsideOpenPeriod counts both outside_subscription and
	// after_close rows.
	//
	// InOpenPeriod counts released rows whose time falls in an active
	// subscription's current billing period and that a price of the plan the
	// subscription was on then takes. Rows Hardcount does not check count here
	// too: a row after the period end, released before that period's invoice
	// is built (the grace), when the subscription goes on.
	InOpenPeriod int `json:"in_open_period"`
	// NoPrice counts released rows whose time falls in a billing period not
	// invoiced yet, whose meter the plan that bills that time prices, but no
	// price of that plan takes their labels (dimension_match).
	NoPrice int `json:"no_price"`
	// NotOnPlan counts released rows whose time falls in a subscription's
	// billing period not invoiced yet, but whose meter the subscription's
	// plan does not price.
	NotOnPlan int `json:"not_on_plan"`
	// OutsideOpenPeriod counts released rows outside every subscription's
	// time (before it started, after it ends, or in another, ended
	// subscription's time), and rows in a period whose
	// invoice is already built. Bill them with a one-off invoice if they
	// should be charged.
	// Hardcount never moves usage onto a later invoice.
	OutsideOpenPeriod int `json:"outside_open_period"`
}

// Release ingests the held rows for one external customer id into the
// given customer, at most once per idempotency key (see
// PostgresStore.ReleaseHeld). Rows stamped after the request's instant
// stay held. The result says which released rows an invoice counts,
// by the rule ingest flags with (classify, open_period.go).
func (s *Service) Release(ctx context.Context, tenantID string, in ReleaseInput) (ReleaseResult, error) {
	if s.held == nil {
		return ReleaseResult{}, ErrHoldUnavailable
	}
	if strings.TrimSpace(in.ExternalCustomerID) == "" {
		return ReleaseResult{}, errs.Required("external_customer_id")
	}
	if strings.TrimSpace(in.CustomerID) == "" {
		return ReleaseResult{}, errs.Required("customer_id")
	}
	// The open period is read BEFORE the write, as ingest reads it
	// (open_period.go). A failed read refuses the release with nothing
	// released.
	period, err := s.releasePeriod(ctx, tenantID, in)
	if err != nil {
		return ReleaseResult{}, err
	}
	now := s.clock.Now(ctx)
	res, err := s.held.ReleaseHeld(ctx, tenantID, ReleaseHeldInput{
		ExternalCustomerID: in.ExternalCustomerID,
		CustomerID:         in.CustomerID,
		MeterIDs:           in.MeterIDs,
		NotAfter:           now,
		Flag:               func(ev *domain.UsageEvent) { s.flag(ev, period) },
	}, s.releaseEmission(ctx, in))
	if err != nil {
		return ReleaseResult{}, err
	}
	out := ReleaseResult{CustomerID: in.CustomerID, StillHeld: res.StillHeld, MoreToRelease: res.MoreToRelease}
	var written []ReleasedUsage
	for _, r := range res.Rows {
		if r.Deduplicated {
			out.Deduplicated++
			continue
		}
		out.Released++
		row := ReleasedUsage{At: r.EventAt, MeterID: in.MeterIDs[r.EventName], Labels: r.Dimensions}
		written = append(written, row)
		// The release has committed: count each written row stored with a
		// billing_status, as every ingest door does (origin backfill, as
		// written).
		recordUnbilled(ctx, domain.UsageEvent{
			CustomerID: in.CustomerID, MeterID: row.MeterID, Timestamp: row.At, Origin: domain.UsageOriginBackfill,
		}, r.BillingStatus)
	}
	countReleased(&out, written, period)
	return out, nil
}

// releaseEmission writes one audit row per release call, on the release
// transaction: a release changes what a customer is billed, like a
// backfill, so it is recorded.
func (s *Service) releaseEmission(ctx context.Context, in ReleaseInput) func(tx *sql.Tx, res ReleaseHeldResult) error {
	if s.audit == nil {
		return nil
	}
	return func(tx *sql.Tx, res ReleaseHeldResult) error {
		written, dedup := 0, 0
		var first, last time.Time
		for i, r := range res.Rows {
			if r.Deduplicated {
				dedup++
			} else {
				written++
			}
			if i == 0 || r.EventAt.Before(first) {
				first = r.EventAt
			}
			if i == 0 || r.EventAt.After(last) {
				last = r.EventAt
			}
		}
		return s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCreate,
			ResourceType:  "usage_event",
			ResourceLabel: in.ExternalCustomerID,
			Metadata: map[string]any{
				"action":               "held_usage_released",
				"external_customer_id": in.ExternalCustomerID,
				"customer_id":          in.CustomerID,
				"released":             written,
				"deduplicated":         dedup,
				"first_event_at":       first.UTC().Format(time.RFC3339),
				"last_event_at":        last.UTC().Format(time.RFC3339),
				"origin":               string(domain.UsageOriginBackfill),
			},
		})
	}
}

// Discard marks the held rows for one external customer id (and one meter
// key, when given) discarded. They stay in the table as a record and are
// never ingested.
func (s *Service) Discard(ctx context.Context, tenantID, externalCustomerID, eventName string) (int, error) {
	if s.held == nil {
		return 0, ErrHoldUnavailable
	}
	if strings.TrimSpace(externalCustomerID) == "" {
		return 0, errs.Required("external_customer_id")
	}
	var emit func(tx *sql.Tx, n int) error
	if s.audit != nil {
		emit = func(tx *sql.Tx, n int) error {
			return s.audit.LogInTx(ctx, tx, audit.Entry{
				Action:        domain.AuditActionDelete,
				ResourceType:  "usage_event",
				ResourceLabel: externalCustomerID,
				Metadata: map[string]any{
					"action":               "held_usage_discarded",
					"external_customer_id": externalCustomerID,
					"event_name":           eventName,
					"rows":                 n,
				},
			})
		}
	}
	return s.held.DiscardHeld(ctx, tenantID, externalCustomerID, eventName, emit)
}

// ReleasedUsage is one released row, for countReleased.
type ReleasedUsage struct {
	At      time.Time
	MeterID string
	// Labels are the row's dimensions, which decide the price that takes it.
	Labels map[string]any
}

// releasePeriod reads the customer's open period. With no reader wired it
// reads nothing, and every row counts as outside.
func (s *Service) releasePeriod(ctx context.Context, tenantID string, in ReleaseInput) (*OpenPeriod, error) {
	if s.periods == nil {
		return nil, nil
	}
	p, err := s.periods.OpenPeriod(ctx, tenantID, in.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("open period: %w", err)
	}
	return p, nil
}

// countReleased counts released rows into out by classify:
//
//   - InOpenPeriod (InOpen, Later): a price of an open period's plan takes
//     it, or it is not checked: after the current period's end, in a period
//     not invoiced yet.
//   - NoPrice (NoPrice): the time falls in an open period whose plan prices
//     the meter, but no price takes the row's labels.
//   - NotOnPlan (NotOnPlan): the time falls in an open period, but its
//     plan does not price the meter.
//   - OutsideOpenPeriod (Outside, AfterClose): everything else, including a
//     time before the plan started, a time in a period whose invoice is
//     already built (Hardcount never re-opens a built invoice), and
//     after the end of a subscription that ends there.
func countReleased(out *ReleaseResult, rows []ReleasedUsage, period *OpenPeriod) {
	for _, row := range rows {
		c, _ := classify(row.At, row.MeterID, row.Labels, period)
		switch c {
		case InOpen, Later:
			out.InOpenPeriod++
		case NoPrice:
			out.NoPrice++
		case NotOnPlan:
			out.NotOnPlan++
		default:
			out.OutsideOpenPeriod++
		}
	}
}
