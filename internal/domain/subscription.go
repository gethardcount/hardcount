package domain

import (
	"time"
)

type SubscriptionStatus string

const (
	SubscriptionActive   SubscriptionStatus = "active"
	SubscriptionCanceled SubscriptionStatus = "canceled"
)

// BeginningOfDayIn snaps `t` to 00:00:00 on its calendar date in `loc`,
// returned as a UTC instant for storage. Day-grade billing needs it, so
// the dates the dashboard shows are the dates billed.
func BeginningOfDayIn(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := t.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc).UTC()
}

// beginningOfMonthIn snaps `t` to 00:00 on the first of its month in `loc`,
// returned as UTC. loc=nil falls back to UTC.
func beginningOfMonthIn(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := t.In(loc)
	return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc).UTC()
}

// LoadLocationOrUTC returns the timezone of that name, or UTC when it is empty
// or unknown. Use it to show dates. To bill, use TenantSettings.Location,
// which returns an error.
func LoadLocationOrUTC(name string) *time.Location {
	if name == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

// AddDaysIn adds n calendar days to t in loc, and returns the time in UTC. The
// time of day stays the same when the clocks change in between. Added in UTC
// it would be an hour off, and could fall on another date. Invoice due dates
// use it. A nil loc means UTC.
func AddDaysIn(t time.Time, n int, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).AddDate(0, 0, n).UTC()
}

// FormatInclusivePeriod returns the period [start, end) as "<first day> –
// <last day>" in loc. The last day is that of the last millisecond. So a
// period that ends at midnight shows the day before ("Jun 1 – Jun 30"), and
// one that a cancel ended at 14:00 shows that day. The dashboard's
// formatCivilPeriod (web-v2/src/lib/dates.ts) does the same.
//
// It returns "" when start equals end. A nil loc means UTC.
func FormatInclusivePeriod(start, end time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	if start.Equal(end) {
		return ""
	}
	last := end.Add(-time.Millisecond)
	if last.Before(start) {
		last = start
	}
	const layout = "Jan 2, 2006"
	return start.In(loc).Format(layout) + " – " + last.In(loc).Format(layout)
}

// NextBillingPeriodEnd returns when the period that starts at periodEnd ends:
// midnight on the first of the next month in loc, the billing timezone
// (ADR-077).
//
// A period can start in mid-month, when the tenant changed their timezone
// (ADR-091) or an older release opened it. It is then a short one, and those
// after it are calendar months.
//
// The month is added in loc and from the first of the month. So the end stays
// at midnight when the clocks change, and January 31 does not skip February. A
// nil loc means UTC.
func NextBillingPeriodEnd(periodEnd time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return beginningOfMonthIn(periodEnd, loc).In(loc).AddDate(0, 1, 0).UTC()
}

// Coverage is the time a subscription's plan bills its usage, read from its
// billing_intervals rows (ADR-101): from the earliest start of a row that
// is not empty to the latest end. End is nil while a row is open. A
// subscription has one plan, its plan_id, over all of it.
type Coverage struct {
	Start time.Time
	End   *time.Time
}

type Subscription struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id,omitempty"`
	DisplayName string `json:"display_name"`
	CustomerID  string `json:"customer_id"`
	// PlanID is the plan the subscription bills now. It is empty only on a
	// canceled subscription that an earlier release left with no plan.
	PlanID                    string             `json:"plan_id,omitempty"`
	Status                    SubscriptionStatus `json:"status"`
	StartedAt                 *time.Time         `json:"started_at,omitempty"`
	CanceledAt                *time.Time         `json:"canceled_at,omitempty"`
	CurrentBillingPeriodStart *time.Time         `json:"current_billing_period_start,omitempty"`
	CurrentBillingPeriodEnd   *time.Time         `json:"current_billing_period_end,omitempty"`
	// CurrentBillingPeriodDisplay is the current period for people, with its
	// last day included: "Jun 1, 2028 – Jun 30, 2028". It is in the billing
	// timezone (ADR-077), worked out on each read, and empty when there is no
	// period. The start and end fields keep the exact times, and the end is
	// not included in those.
	CurrentBillingPeriodDisplay string `json:"current_billing_period_display,omitempty"`
	// BillingFailure is set while the billing run fails on what this
	// subscription has due now, and nil otherwise (ADR-119). The store fills
	// it on a read; nothing saves it from here.
	BillingFailure *BillingFailure `json:"billing_failure,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}
