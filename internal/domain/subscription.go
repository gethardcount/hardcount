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

// LoadLocationOrUTC resolves an IANA timezone name to a *time.Location,
// falling back to UTC on empty/invalid input — the shared tenant-TZ resolution
// used at render boundaries (PDF) and anywhere a tenant_settings.Timezone needs
// turning into a Location for ADR-058 calendar math.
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

// AddDaysIn advances t by n calendar days in loc and returns a UTC instant.
// The day add runs on the civil calendar of loc, so the wall-clock time stays
// the same across a DST change. A plain t.AddDate(0, 0, n) on a UTC instant
// adds n×24h instead, which lands one hour off in loc when the span crosses a
// DST change and can move the result across civil midnight.
// Day-grade deadlines read as dates in the tenant timezone (invoice due dates)
// go through here. loc=nil falls back to UTC.
func AddDaysIn(t time.Time, n int, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).AddDate(0, 0, n).UTC()
}

// InclusiveDisplayEnd converts a half-open period_end (the EXCLUSIVE boundary,
// = the next period's start) into the last calendar day FULLY covered by the
// period, in the tenant timezone `loc` — the industry-standard inclusive
// display end ("Jun 1 – Jun 30", not the exclusive "Jun 1 – Jul 1"). Storage
// stays half-open; this is render-only.
//
// It snaps the exclusive end to civil midnight in `loc`, then steps back ONE
// CALENDAR day. The calendar step (not a 24h instant subtraction) is essential:
// 24h-before an instant at a DST boundary, or a non-midnight end, lands on the
// wrong civil date — the same off-by-one class as ADR-058. loc=nil → UTC.
// Returns a loc-located civil-midnight time; format it with loc-reading layouts
// (e.g. "Jan 2, 2006") — never via UTC fields.
func InclusiveDisplayEnd(periodEnd time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := periodEnd.In(loc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	return midnight.AddDate(0, 0, -1)
}

// FormatInclusivePeriod renders the human period string
// "<start> – <inclusiveEnd>" using inclusive display dates in loc — the single
// backend-authored value every render surface (PDF, hosted, dashboard, list)
// shows verbatim, so the period cannot drift across the Go and TS runtimes (and
// the subtle ADR-058 civil-day math lives in exactly one place). Both ends are
// rendered date-only in the tenant timezone. Returns "" when start == end (a
// one-off / no-period invoice — Stripe/Chargebee/Lago all omit the period
// there) so callers show no period row. Clamps the inclusive end to >= the
// start's civil day so a sub-day stub never renders an inverted range.
func FormatInclusivePeriod(start, end time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	if start.Equal(end) {
		return ""
	}
	startLocal := start.In(loc)
	startCivil := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, loc)
	inc := InclusiveDisplayEnd(end, loc)
	if inc.Before(startCivil) {
		inc = startCivil
	}
	const layout = "Jan 2, 2006"
	return startCivil.Format(layout) + " – " + inc.Format(layout) //tz:ok — both values constructed IN loc above (time.Date(..., loc)); the zone is applied at construction, not at render
}

// NextBillingPeriodEnd returns the end of the period a close opens at
// periodEnd: 00:00 on the first of the next month in loc, the billing
// timezone (ADR-077). It counts from the first of periodEnd's month, so a
// period that ends mid-month is followed by a short one to the first, and
// every period after that is a calendar month. A period ends mid-month when
// an earlier release opened it on an anniversary or yearly plan, or when the
// tenant's timezone changed since it opened (ADR-091).
//
// The month is added in loc, not to the UTC instant, so the boundary stays
// at midnight there across DST changes and month lengths (ADR-058). Taking
// the first of the month before adding keeps January 31 from overflowing
// past February. loc=nil falls back to UTC.
func NextBillingPeriodEnd(periodEnd time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return beginningOfMonthIn(periodEnd, loc).In(loc).AddDate(0, 1, 0).UTC()
}

// PlanInterval is one row of billing_intervals (ADR-101): the plan that
// covered the subscription over [StartsAt, EndsAt). EndsAt nil means the row
// is still open. Within one subscription no two rows overlap.
type PlanInterval struct {
	PlanID   string     `json:"plan_id"`
	StartsAt time.Time  `json:"starts_at"`
	EndsAt   *time.Time `json:"ends_at,omitempty"`
}

// MeterCoverageEnd is an instant at which a subscription stopped covering a
// meter: one of its billing_intervals ended, on a plan that priced the meter
// for that subscription. The billing engine reads another subscription's ends
// on the same customer and meter as the floor of a usage window (ADR-012
// amendment 2026-10-22).
type MeterCoverageEnd struct {
	MeterID string
	EndsAt  time.Time
}

// SubscriptionIntervals is a subscription with all its billing_intervals, in
// start order. The floor of a usage window is built from the customer's other
// subscriptions in this form (billing.CoverageEnds).
type SubscriptionIntervals struct {
	Subscription Subscription
	Intervals    []PlanInterval
}

type Subscription struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id,omitempty"`
	Code        string `json:"code"`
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
	// CurrentBillingPeriodDisplay is the human period string with the INCLUSIVE
	// last covered day ("Jun 1, 2028 – Jun 30, 2028"), rendered date-only in the
	// org's billing timezone (ADR-077) — the exact analogue of
	// Invoice.BillingPeriodDisplay. Computed on read (never persisted); the raw
	// half-open Current*Period*Start/End above are unchanged (SDK/wire contract
	// stays half-open). Empty when the sub has no current period. Backend-authored
	// so the inclusive end can't drift across the Go and TS runtimes.
	CurrentBillingPeriodDisplay string     `json:"current_billing_period_display,omitempty"`
	NextBillingAt               *time.Time `json:"next_billing_at,omitempty"`
	// BillingFailure is set while the billing run is failing on the work
	// this subscription has due now, and nil otherwise (ADR-119). Composed at
	// the store's row scan; never written through this struct.
	BillingFailure *BillingFailure `json:"billing_failure,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}
