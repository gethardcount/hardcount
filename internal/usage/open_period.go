package usage

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A written usage row carries a billing_status when Hardcount finds a reason no
// invoice bills it. The status is what Hardcount found when the row
// arrived, checked against the customer's subscription, its plan's
// prices in force, and the invoices already built at that moment. A present
// status was true then. No status means Hardcount found no reason then; it is
// not a promise that the row will be billed, and a later change can change
// the outcome either way. The invoice is the final answer.
//
// Hardcount stores such an event and answers 2xx. Each door works the status
// out before the insert, and the insert stores it in usage_events.billing_status,
// with usage_events.plan_id for no_price and not_on_plan (flag); Home's list
// of usage no price bills reads those two (unpriced.go). The event answer
// carries the status, the batch answer carries it per event and counts each,
// the LiteLLM answer and the held-usage release count them, and
// hardcount_usage_unbilled_total{reason, origin} counts every written row by
// status. The statuses:
//
//   - after_close: its billing period was already invoiced, whatever the
//     plan prices now. Only a one-off invoice can bill it.
//   - no_price: the subscription's plan prices its meter, but no price of
//     that plan takes the event's labels (dimension_match).
//   - not_on_plan: a subscription held its time, but its plan does not price
//     the meter.
//   - outside_subscription: no active subscription billed its time: the
//     customer has none, or the time is before its billing started or after
//     it ends.
//
// Three spans place an event:
//   - coverage (domain.Coverage): the time the subscription's plan bills,
//     from the earliest start to the latest end of its billing_intervals
//     rows (coverageOf, read by subscription.PostgresStore's Coverage, which
//     OpenPeriod in api/adapters.go calls). It starts when the plan started.
//     A billing interval written before v0.15.0 starts at 00:00 of the
//     plan's first day instead.
//   - the window (billing.WindowOf): the current period cut to the coverage,
//     the time the plan bills usage in this period.
//   - BilledFrom: the coverage's start, where the close began to bill the
//     subscription. An empty coverage has none.
//
// Inside a current period an event is placed by the window, not by the
// period, so usage from before the plan started is outside_subscription.
// Before the current period, an event at or after BilledFrom is after_close.
//
// Time at or after the current period's end is not checked (Later, no
// billing_status): the prices at its own period's pin are not known while
// the current period's close has not run, and the close can be behind by
// more than one period.
//
// If the plan of an event at or after the current period's end prices the
// meter but no price takes the event, that period's close logs its
// unpriced-usage WARN.
//
// The rule is one function, classify, shared by ingest and the held-usage
// release. Ingest reads the open period, with its plan's prices from its pin,
// BEFORE it writes the event, and that order is what keeps after_close true.
// Every writer of a period start (the cycle close, BillDueNow) reads the
// period's usage first, and only then moves the period start past it, in the
// transaction that commits the close (billing's commitPeriodClose, whose
// first statement is subscription.ClosePeriodTx). So when ingest's read
// already shows the new period start, the close's usage read came before this
// event was written, and nothing counted it.
//
// The read is not a lock. A subscription created or canceled between the read
// and the write can make a flag wrong: a new one can bill the event. The
// LiteLLM door reads once per /spend request, so for it the gap is the
// whole request.
//
// An event is checked against the prices in force at its own time
// (PriceSet.at): those at its plan's pin, changed by each from_now version
// read with them. no_price holds for the
// same reason the close's price does: a price set is fixed at its pin, and
// a next_period price written later is in force from the next period. That
// needs the pin to have passed when the prices are read. A pin still ahead
// can still get a price saved now, so no flag is drawn from its prices
// (PriceSet.Ahead).
//
// The instants come from two clocks. The pin's are set by the server: a
// subscription's started_at is the server's clock when the plan started, and a
// period start is a calendar boundary the server works out. The clock the read
// compares the pin with (PinsRead.ReadAt) and every price version's valid_from
// are the database's: now() and clock_timestamp(). An event's time is its
// sender's, or the request's instant when it has none. So a subscription whose
// server-set start is ahead of the database's clock is Ahead until the
// database catches up, and its events draw no no_price or not_on_plan flag
// meanwhile.
//
// Two price writes can still make a no_price or not_on_plan flag wrong,
// and both are stated here instead of closed. Closing them
// would take a lock on the plan on every ingest, or drop the flag for every
// event a sender stamps ahead of the database's clock.
//   - A write whose transaction started before this read and commits after
//     it. It can span the pin, or save a from_now version before the event.
//   - A from_now version saved after this read, before the event's time. An
//     event can be stamped at most 5 minutes ahead.

// The billing_status values (UsageEvent.BillingStatus).
const (
	BillingStatusAfterClose          = "after_close"
	BillingStatusNoPrice             = "no_price"
	BillingStatusNotOnPlan           = "not_on_plan"
	BillingStatusOutsideSubscription = "outside_subscription"
)

// Class is where one usage row falls against a customer's open period.
type Class int

const (
	// Outside: the customer's active subscription does not bill the row's
	// time: it is before the subscription's billing started, or after its
	// end, or the customer has no active subscription.
	Outside Class = iota
	// NotOnPlan: an open period of a subscription holds the row's time, but
	// its plan does not price the meter then.
	NotOnPlan
	// AfterClose: a subscription already invoiced the row's time (a period
	// since its billing started, before the current one), and no future
	// invoice counts it, whatever the plan prices now: a price added now
	// would not bill the row.
	AfterClose
	// NoPrice: the time falls in an open period whose plan prices the meter
	// then, but no price of the plan in force then takes the row's labels.
	NoPrice
	// Later: not checked. The row's time is at or after the current
	// period's end, and the subscription goes on: a period not invoiced yet
	// holds it, but its plan's prices then are not known yet.
	Later
	// InOpen: an open period's invoice counts it.
	InOpen
)

// BillingStatus is the billing_status a written row of class c answers
// with: "" when Hardcount found no reason no invoice bills the row (InOpen),
// and when it was not checked (Later).
func (c Class) BillingStatus() string {
	switch c {
	case Outside:
		return BillingStatusOutsideSubscription
	case NotOnPlan:
		return BillingStatusNotOnPlan
	case AfterClose:
		return BillingStatusAfterClose
	case NoPrice:
		return BillingStatusNoPrice
	default:
		return ""
	}
}

// PriceSet is a plan's prices in one period as ingest matches them: at its
// pin, and from each change inside the period.
type PriceSet struct {
	// Ahead: the pin had not passed when the prices were read, so a price
	// saved later can still be in force at it. No flag is drawn from such a
	// set.
	Ahead bool
	// ByMeter holds, by meter id, the dimension_match of each price of the
	// meter at the pin. A meter missing from it is not priced then.
	ByMeter map[string][]map[string]string
	// Changes holds the plan's prices from each instant inside the period
	// at which a from_now version takes effect, in time order. From a
	// change's From, its ByMeter is the plan's prices.
	Changes []PricesFrom
}

// PricesFrom is a plan's prices from From: ByMeter as in PriceSet.
type PricesFrom struct {
	From    time.Time
	ByMeter map[string][]map[string]string
}

// at returns the plan's prices in force at t: those of the latest change at
// or before t, else the pin's.
func (ps PriceSet) at(t time.Time) map[string][]map[string]string {
	by := ps.ByMeter
	for _, c := range ps.Changes {
		if c.From.After(t) {
			break
		}
		by = c.ByMeter
	}
	return by
}

// takes reports whether a price whose dimension_match is match takes an event
// with labels: every key of match is a label whose value is the same string.
// It is the close's `properties @> dimension_match` (usage AggregateClaims)
// for string match values, which are the only kind a price's match holds: a
// number or boolean label never equals a string, and labels the match does not
// name do not matter.
func takes(match map[string]string, labels map[string]any) bool {
	for k, want := range match {
		got, ok := labels[k].(string)
		if !ok || got != want {
			return false
		}
	}
	return true
}

// classOf places a row of meterID at time at by the prices in force then:
// InOpen when a price of the meter takes labels, NoPrice when the plan
// prices the meter but none takes them, else NotOnPlan. A set whose pin is
// ahead is InOpen: a price saved now can still take the row.
func (ps PriceSet) classOf(meterID string, labels map[string]any, at time.Time) Class {
	if ps.Ahead {
		return InOpen
	}
	matches, ok := ps.at(at)[meterID]
	if !ok {
		return NotOnPlan
	}
	for _, m := range matches {
		if takes(m, labels) {
			return InOpen
		}
	}
	return NoPrice
}

// OpenPeriod is what classify needs from the customer's active subscription.
// Build it with OpenPeriodOf.
type OpenPeriod struct {
	// Start and End are the current billing period [Start, End).
	Start, End time.Time
	// BilledFrom is where the close began to bill the subscription's usage: the
	// start of its billing interval. Nil when unknown: nothing before Start
	// is then after_close.
	BilledFrom *time.Time
	// PlanID is the subscription's plan, and Prices its prices in the period.
	PlanID string
	Prices PriceSet
	// From and To are the subscription's window in the period
	// (billing.WindowOf): the time [From, To) its plan bills usage. Empty when
	// it bills none of the period.
	From, To time.Time
}

// OpenPeriodOf builds sub's OpenPeriod. [from, to) is its window in its
// current period (billing.WindowOf). prices are its plan's prices in the
// period: at the plan's pin (billing.PinOf), and from each change after it.
// billedFrom is where the close began to bill sub. ok is false when sub is
// not active or has no current period.
func OpenPeriodOf(sub domain.Subscription, from, to time.Time, prices PriceSet, billedFrom *time.Time) (OpenPeriod, bool) {
	if sub.Status != domain.SubscriptionActive {
		return OpenPeriod{}, false
	}
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return OpenPeriod{}, false
	}
	return OpenPeriod{
		Start:      *sub.CurrentBillingPeriodStart,
		End:        *sub.CurrentBillingPeriodEnd,
		BilledFrom: billedFrom,
		PlanID:     sub.PlanID,
		Prices:     prices,
		From:       from,
		To:         to,
	}, true
}

// classify places one row of meter meterID at time at, with labels, against
// p, the customer's open period:
//   - no open period (p nil): Outside.
//   - at >= End (the grace before End's invoice, or a close running late):
//     Later, not checked. Never AfterClose: a later close bills it.
//   - Start <= at < End: inPeriod.
//   - at < Start, at or past BilledFrom: AfterClose. That period was
//     invoiced; what the plan prices now does not change that.
//   - else Outside.
//
// A price set whose pin is ahead answers InOpen (classOf). planID is set
// only for NoPrice and NotOnPlan (inPeriod).
func classify(at time.Time, meterID string, labels map[string]any, p *OpenPeriod) (c Class, planID string) {
	switch {
	case p == nil:
		return Outside, ""
	case !at.Before(p.End):
		return Later, ""
	case !at.Before(p.Start):
		return p.inPeriod(at, meterID, labels)
	case p.BilledFrom != nil && !at.Before(*p.BilledFrom):
		return AfterClose, ""
	}
	return Outside, ""
}

// inPeriod places a row Start <= at < End as the close bills the period,
// with the plan a NoPrice or NotOnPlan row names:
//   - outside the window: Outside. It is before the subscription's plan
//     started, or after its billing interval ended, so the subscription does
//     not bill it.
//   - else by the plan's prices at at (classOf): InOpen if a price takes the
//     labels, NoPrice if none does, NotOnPlan if the plan did not price the
//     meter then.
func (p OpenPeriod) inPeriod(at time.Time, meterID string, labels map[string]any) (Class, string) {
	if at.Before(p.From) || !at.Before(p.To) {
		return Outside, ""
	}
	if c := p.Prices.classOf(meterID, labels, at); c != InOpen {
		return c, p.PlanID
	}
	return InOpen, ""
}

// OpenPeriodReader reads what ingest and the held-usage release classify
// against. Implemented in internal/api from the subscription store and the
// pricing store.
type OpenPeriodReader interface {
	// OpenPeriod returns the OpenPeriod of the customer's active
	// subscription, with its plan's prices from its pin; nil when they have
	// none.
	OpenPeriod(ctx context.Context, tenantID, customerID string) (*OpenPeriod, error)
}

// periodCache holds one request's open-period reads, so a batch reads each
// customer's period, and the prices it names, once. Every read still
// happens before the writes it classifies. Not for concurrent use.
type periodCache struct {
	periods map[string]*OpenPeriod // by customer id; nil: read, and none
}

type periodCacheKey struct{}

// WithPeriodCache returns ctx carrying a cache for the open-period reads of
// the ingest calls made with it. A door that ingests many rows one call at a
// time (the LiteLLM callback) uses it for its request.
func WithPeriodCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, periodCacheKey{}, &periodCache{periods: map[string]*OpenPeriod{}})
}

func periodCacheFrom(ctx context.Context) *periodCache {
	if c, ok := ctx.Value(periodCacheKey{}).(*periodCache); ok {
		return c
	}
	return &periodCache{periods: map[string]*OpenPeriod{}}
}

// openPeriodFor reads the customer's open period before the write. With no
// reader wired it reads nothing, and every row is Outside, answered and
// stored with no billing_status (statusOf). A failed read is returned as
// storeUnavailable: the doors answer 503 and nothing is written, the same
// contract as a failed customer or meter lookup.
func (s *Service) openPeriodFor(ctx context.Context, tenantID, customerID string, cache *periodCache) (*OpenPeriod, error) {
	if s.periods == nil {
		return nil, nil
	}
	if p, ok := cache.periods[customerID]; ok {
		return p, nil
	}
	p, err := s.periods.OpenPeriod(ctx, tenantID, customerID)
	if err != nil {
		return nil, storeUnavailable("open period", err)
	}
	cache.periods[customerID] = p
	return p, nil
}

var unbilledEvents *prometheus.CounterVec

func init() {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_usage_unbilled_total",
		Help: "Usage events written with a billing_status, what Hardcount found when the event arrived (reason: after_close, no_price, not_on_plan, outside_subscription). Counted once per written row; a replay is not counted.",
	}, []string{"reason", "origin"})
	if err := prometheus.DefaultRegisterer.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			unbilledEvents = are.ExistingCollector.(*prometheus.CounterVec)
		} else {
			panic(err)
		}
	} else {
		unbilledEvents = c
	}
}

// UnbilledCounts counts written rows by billing_status: the batch and
// LiteLLM answers carry them.
type UnbilledCounts struct {
	AfterClose          int `json:"after_close"`
	NoPrice             int `json:"no_price"`
	NotOnPlan           int `json:"not_on_plan"`
	OutsideSubscription int `json:"outside_subscription"`
}

// Add counts one row answered with status ("" counts nothing).
func (u *UnbilledCounts) Add(status string) {
	switch status {
	case BillingStatusAfterClose:
		u.AfterClose++
	case BillingStatusNoPrice:
		u.NoPrice++
	case BillingStatusNotOnPlan:
		u.NotOnPlan++
	case BillingStatusOutsideSubscription:
		u.OutsideSubscription++
	}
}

// Plus is u and o counted together.
func (u UnbilledCounts) Plus(o UnbilledCounts) UnbilledCounts {
	return UnbilledCounts{
		AfterClose:          u.AfterClose + o.AfterClose,
		NoPrice:             u.NoPrice + o.NoPrice,
		NotOnPlan:           u.NotOnPlan + o.NotOnPlan,
		OutsideSubscription: u.OutsideSubscription + o.OutsideSubscription,
	}
}

// statusOf is the billing_status for a row classify put in class, set
// before the insert (flag). With no open-period reader wired nothing was
// read, so nothing is claimed.
func (s *Service) statusOf(class Class) string {
	if s.periods == nil {
		return ""
	}
	return class.BillingStatus()
}

// flag sets on ev, before the write, what the write stores with it: its
// billing_status against period, the open period read before the write, and
// for no_price and not_on_plan the plan classify names.
func (s *Service) flag(ev *domain.UsageEvent, period *OpenPeriod) {
	class, planID := classify(ev.Timestamp, ev.MeterID, ev.Dimensions, period)
	ev.BillingStatus = s.statusOf(class)
	if ev.BillingStatus != "" {
		ev.PlanID = planID
	}
}

// recordUnbilled counts one written row answered with a billing_status, and logs
// an after_close row (the other statuses are a setup to fix, not a late
// event, and could be every event of a customer: the answer and the counter
// say so). Called only after the write committed, for rows the write
// inserted.
func recordUnbilled(ctx context.Context, ev domain.UsageEvent, status string) {
	if status == "" {
		return
	}
	unbilledEvents.WithLabelValues(status, string(ev.Origin)).Inc()
	if status != BillingStatusAfterClose {
		return
	}
	slog.WarnContext(ctx, "usage event arrived after its period was invoiced — stored, billed on no invoice",
		"customer_id", ev.CustomerID,
		"meter_id", ev.MeterID,
		"timestamp", ev.Timestamp,
		"origin", string(ev.Origin),
	)
}
