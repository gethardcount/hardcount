package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// The reasons an unpriced usage line gives.
const (
	// UnpricedNoPrice: the plan has prices on the meter, but none takes
	// the line's labels.
	UnpricedNoPrice = "no_price"
	// UnpricedNotOnPlan: the plan has no price on the meter.
	UnpricedNotOnPlan = "not_on_plan"
)

// UnpricedUsageLine is usage no price bills, summed for one plan, one meter
// and the labels the meter's prices name (usage/unpriced.go). Home's list
// (GET /v1/usage/unpriced) and the usage.unpriced webhook carry it.
type UnpricedUsageLine struct {
	PlanID  string `json:"plan_id"`
	MeterID string `json:"meter_id"`
	// Reason is UnpricedNoPrice or UnpricedNotOnPlan, by the plan's prices
	// from now on.
	Reason string `json:"reason"`
	// Labels are the line's labels, as the events carried them.
	Labels    map[string]any  `json:"labels"`
	Quantity  decimal.Decimal `json:"quantity"`
	Events    int64           `json:"events"`
	Customers int64           `json:"customers"`
	// FirstAt is the event time of the line's first event in what was read.
	FirstAt time.Time `json:"first_at"`
	// ProviderCostCents is the provider cost the events carried, in US
	// cents, as on each event (provider_cost_cents). EventsWithoutCost
	// counts the events that carried none.
	ProviderCostCents decimal.Decimal `json:"provider_cost_cents"`
	EventsWithoutCost int64           `json:"events_without_cost"`
}

// The most one usage.unpriced event carries: 100 lines, and lines whose
// JSON adds up to 256 KiB. A label's value can be as long as a request
// allows, so the line count alone does not bound the event.
const (
	UnpricedReportMaxLines = 100
	UnpricedReportMaxBytes = 256 << 10
)

// UnpricedUsageReport is the resource of a usage.unpriced event: the usage
// no price bills that arrived from From up to To, for one account and mode.
type UnpricedUsageReport struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Lines are the first lines, most events first, within the caps.
	Lines []UnpricedUsageLine `json:"lines"`
	// LinesTotal and EventsTotal count every line and event in the span,
	// those left out of Lines too. Truncated says some were.
	LinesTotal  int   `json:"lines_total"`
	EventsTotal int64 `json:"events_total"`
	Truncated   bool  `json:"truncated"`
}

// NewUnpricedUsageReport is the report of lines: as many of the first as
// the caps allow, and the totals of all. The caller sorts lines most events
// first.
func NewUnpricedUsageReport(from, to time.Time, lines []UnpricedUsageLine) UnpricedUsageReport {
	r := UnpricedUsageReport{From: from, To: to, Lines: []UnpricedUsageLine{}, LinesTotal: len(lines)}
	size := 0
	for _, l := range lines {
		r.EventsTotal += l.Events
		b, _ := json.Marshal(l)
		size += len(b)
		if len(r.Lines) == UnpricedReportMaxLines || size > UnpricedReportMaxBytes {
			r.Truncated = true
			continue
		}
		r.Lines = append(r.Lines, l)
	}
	return r
}

// UnpricedUsageWebhookData is the data of a usage.unpriced event: the
// report under "unpriced_usage".
func UnpricedUsageWebhookData(r UnpricedUsageReport) map[string]any {
	return webhookData(WebhookResourceUnpricedUsage, r, nil)
}
