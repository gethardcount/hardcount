package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// MaxIdempotencyKeyLen is the longest idempotency key Hardcount accepts, in
// characters: an event's idempotency_key and the Idempotency-Key header. A
// longer key could pass and then fail its unique index (Postgres caps a btree
// row near 2.7 KB) on every retry; 255 characters is at most 1,020 bytes.
const MaxIdempotencyKeyLen = 255

// UsageEvent is one event of usage. Quantity is a decimal, so a part of a
// unit, such as half a GPU-hour, is exact. The API sends it as a string
// ("0.50"), and accepts a number or a string.
type UsageEvent struct {
	ID             string          `json:"id"`
	TenantID       string          `json:"tenant_id,omitempty"`
	CustomerID     string          `json:"customer_id"`
	MeterID        string          `json:"meter_id"`
	Quantity       decimal.Decimal `json:"quantity"`
	Dimensions     map[string]any  `json:"dimensions,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Timestamp      time.Time       `json:"timestamp"`

	// ProviderCostMicros is what this event cost the operator at their
	// provider, in millionths of a dollar (ADR-079). It is worked out when the
	// event arrives, so a later change of rates does not change it. Nil means
	// not known: no rate matches, or the event is from before this was kept.
	// Only the operator sees it. The API sends it as provider_cost_cents
	// (MarshalJSON).
	ProviderCostMicros *int64 `json:"-"`
	// ProviderCostSource says where the cost comes from: 'table' from
	// provider_cost_rates, 'observed' from the sender, which wins over the
	// table, and 'not_applicable' when the event has nothing to look a cost up
	// by. Empty means the cost is not known.
	ProviderCostSource string `json:"provider_cost_source,omitempty"`

	// BillingStatus is why no invoice will bill this event, as found when it
	// arrived: after_close, no_price, not_on_plan or outside_subscription
	// (usage/open_period.go). It is saved with the event, so the same event
	// sent again gets the same answer. Empty means no such reason was found
	// then, not that the event will be billed.
	BillingStatus string `json:"billing_status,omitempty"`
	// PlanID is set only on a no_price or not_on_plan row: the plan whose
	// time holds the row, the one a price would have to be added to. Home's
	// list of usage no price bills reads it.
	PlanID string `json:"-"`
}

// MarshalJSON sends the provider cost as provider_cost_cents, a decimal
// string in cents. Every *_cents field is in the currency's minor unit
// (ADR-130 §3). The stored micro-dollars convert exactly:
// cents = micros ÷ 10^4.
func (e UsageEvent) MarshalJSON() ([]byte, error) {
	type wire UsageEvent
	var cents *decimal.Decimal
	if e.ProviderCostMicros != nil {
		c := MicrosToCents(*e.ProviderCostMicros)
		cents = &c
	}
	return json.Marshal(struct {
		wire
		ProviderCostCents *decimal.Decimal `json:"provider_cost_cents,omitempty"`
	}{wire(e), cents})
}

// MicrosToCents converts micro-dollars, the unit provider costs are stored
// in, to cents: exactly micros × 10^-4.
func MicrosToCents(micros int64) decimal.Decimal {
	return decimal.New(micros, -4)
}

// ProviderCostRate is what the operator pays a provider for one token of a
// type (ADR-079). UnitCostCents is in cents and a decimal, because real rates
// go down to 0.00015 cents. A rate is edited in place, and events keep the
// cost they were given.
type ProviderCostRate struct {
	ID            string          `json:"id"`
	TenantID      string          `json:"tenant_id,omitempty"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	TokenType     string          `json:"token_type"`
	UnitCostCents decimal.Decimal `json:"unit_cost_cents"`
	Currency      string          `json:"currency"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	// ListUnitCostCents is the rate a price list last wrote for this cost,
	// unset when no list wrote it. A cost whose rate differs from it was
	// set by a person. It is not on the wire.
	ListUnitCostCents decimal.NullDecimal `json:"-"`
}
