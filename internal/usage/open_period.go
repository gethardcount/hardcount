package usage

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gethardcount/hardcount/internal/domain"
)

// This file finds an event's billing_status: why no invoice will bill it, as
// far as Hardcount can tell when it arrives. The event is stored either way.
//   - after_close: its billing period is already invoiced. Only a one-off
//     invoice can bill it.
//   - no_price: the plan prices the meter, but no price takes the event's
//     labels.
//   - not_on_plan: the customer has a plan, but it does not price the meter.
//   - outside_subscription: no active subscription bills the event's time.
//
// No status is not a promise that the event will be billed: a later change
// can still change that. The invoice is the final answer.
//
// The current period is read before the event is written, and after_close
// depends on that order. The billing run reads a period's usage first and
// only then moves the subscription to the next period, in one transaction
// (billing's commitPeriodClose). So if ingest already sees the next period,
// the invoice was built without this event.
//
// The read takes no lock, so a status can be wrong in rare cases:
//   - A subscription is created or canceled between the read and the write.
//     For LiteLLM that is the length of a whole request.
//   - A price is saved by a transaction that was open during the read, or
//     saved just before the time of an event dated up to 5 minutes ahead.
//
// A lock on the plan for every event would close these, at the cost of
// slowing all ingest.
//
// Three words place an event. A plan's coverage is the time it bills, over
// all periods. Its window is the part of the current period it covers. Its
// pin is the instant whose prices the period uses.
//
// The pin comes from the server's clock, and prices are dated by the
// database's. If the pin is still ahead of the database's clock, a price
// saved now could count, so the event gets no no_price or not_on_plan
// (PriceSet.Ahead).

// The billing_status values (UsageEvent.BillingStatus).
const (
	BillingStatusAfterClose          = "after_close"
	BillingStatusNoPrice             = "no_price"
	BillingStatusNotOnPlan           = "not_on_plan"
	BillingStatusOutsideSubscription = "outside_subscription"
)

// Class says how an event will be billed, given the customer's current
// period.
type Class int

const (
	// Outside: the active subscription does not bill the event's time, or
	// there is no active subscription.
	Outside Class = iota
	// NotOnPlan: the subscription bills the event's time, but its plan has no
	// price on the meter then.
	NotOnPlan
	// AfterClose: the event's time is in an earlier period, already invoiced.
	AfterClose
	// NoPrice: the plan prices the meter, but no price takes the event's
	// labels.
	NoPrice
	// Later: the event's time is at or after the end of the current period.
	// Its prices are not known yet, so it is not checked.
	Later
	// InOpen: the current period's invoice will bill it.
	InOpen
)

// BillingStatus returns the billing_status of an event of this class. It is
// "" for InOpen, which will be billed, and for Later, which was not checked.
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

// PriceSet is what each price of a plan matches in one period: at the pin,
// and after each change inside the period.
type PriceSet struct {
	// Ahead is true when the pin was still in the future when the prices were
	// read. A price saved later could then still count.
	Ahead bool
	// ByMeter holds the dimension_match of each price at the pin, by meter
	// ID. A meter that is not in it has no price.
	ByMeter map[string][]map[string]string
	// Changes holds the prices after each change that takes effect inside the
	// period, in time order.
	Changes []PricesFrom
}

// PricesFrom is all the plan's prices from the time From, as in
// PriceSet.ByMeter.
type PricesFrom struct {
	From    time.Time
	ByMeter map[string][]map[string]string
}

// at returns the prices in force at t.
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

// takes reports whether a price that matches on match takes an event with
// these labels: the event has every label of match, with the same string
// value. The invoice asks Postgres the same question (properties @>
// dimension_match, in AggregateClaims), and the two must agree.
func takes(match map[string]string, labels map[string]any) bool {
	for k, want := range match {
		got, ok := labels[k].(string)
		if !ok || got != want {
			return false
		}
	}
	return true
}

// classOf returns InOpen, NoPrice or NotOnPlan for an event of meterID at a
// time inside the plan's window.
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

// OpenPeriod is the current period of the customer's active subscription,
// with what classify needs. OpenPeriodOf makes one.
type OpenPeriod struct {
	// Start and End are the current billing period [Start, End).
	Start, End time.Time
	// BilledFrom is when the subscription's billing started. An event between
	// it and Start was in an invoiced period. When nil, nothing is
	// after_close.
	BilledFrom *time.Time
	PlanID     string
	Prices     PriceSet
	// From and To are the plan's window: the part of the period it bills.
	// They are equal when it bills none of it.
	From, To time.Time
}

// OpenPeriodOf returns sub's OpenPeriod. from and to are its window
// (billing.WindowOf), and prices its plan's prices in the period. It returns
// false when sub is not active or has no current period.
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

// classify says how an event of meterID at time at will be billed, given p,
// the customer's current period. The checks run in this order:
//   - no current period: Outside;
//   - at or after the period's end: Later. It is never AfterClose, because an
//     invoice still to come will bill it;
//   - inside the period: inPeriod decides;
//   - before the period but after billing started: AfterClose;
//   - before billing started: Outside.
//
// planID is set only for NoPrice and NotOnPlan.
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

// inPeriod is classify for a time inside the current period: Outside if the
// plan does not bill that time, or else what the plan's prices then say
// (classOf).
func (p OpenPeriod) inPeriod(at time.Time, meterID string, labels map[string]any) (Class, string) {
	if at.Before(p.From) || !at.Before(p.To) {
		return Outside, ""
	}
	if c := p.Prices.classOf(meterID, labels, at); c != InOpen {
		return c, p.PlanID
	}
	return InOpen, ""
}

// OpenPeriodReader reads a customer's current period. internal/api implements
// it.
type OpenPeriodReader interface {
	// OpenPeriod returns nil when the customer has no active subscription.
	OpenPeriod(ctx context.Context, tenantID, customerID string) (*OpenPeriod, error)
}

// periodCache remembers the periods read during one request, by customer ID.
// A nil entry is a customer with no active subscription. It is not safe for
// concurrent use.
type periodCache struct {
	periods map[string]*OpenPeriod
}

type periodCacheKey struct{}

// WithPeriodCache returns ctx with a cache, so a request that stores many
// calls one by one, as LiteLLM's does, reads each customer's period once.
func WithPeriodCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, periodCacheKey{}, &periodCache{periods: map[string]*OpenPeriod{}})
}

func periodCacheFrom(ctx context.Context) *periodCache {
	if c, ok := ctx.Value(periodCacheKey{}).(*periodCache); ok {
		return c
	}
	return &periodCache{periods: map[string]*OpenPeriod{}}
}

// openPeriodFor returns the customer's current period, from the cache or the
// database. A failed read is errs.ErrUnavailable: the client gets a 503 and
// nothing is written.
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
	}, []string{"reason"})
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

// UnbilledCounts counts stored events by billing_status.
type UnbilledCounts struct {
	AfterClose          int `json:"after_close"`
	NoPrice             int `json:"no_price"`
	NotOnPlan           int `json:"not_on_plan"`
	OutsideSubscription int `json:"outside_subscription"`
}

// Add counts one event. An empty status counts nothing.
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

// Plus returns the sum of u and o.
func (u UnbilledCounts) Plus(o UnbilledCounts) UnbilledCounts {
	return UnbilledCounts{
		AfterClose:          u.AfterClose + o.AfterClose,
		NoPrice:             u.NoPrice + o.NoPrice,
		NotOnPlan:           u.NotOnPlan + o.NotOnPlan,
		OutsideSubscription: u.OutsideSubscription + o.OutsideSubscription,
	}
}

// statusOf returns class's billing_status, or "" when no reader is set,
// because then nothing was checked.
func (s *Service) statusOf(class Class) string {
	if s.periods == nil {
		return ""
	}
	return class.BillingStatus()
}

// flag sets ev's billing_status from period, and its plan when the status is
// no_price or not_on_plan.
func (s *Service) flag(ev *domain.UsageEvent, period *OpenPeriod) {
	class, planID := classify(ev.Timestamp, ev.MeterID, ev.Dimensions, period)
	ev.BillingStatus = s.statusOf(class)
	if ev.BillingStatus != "" {
		ev.PlanID = planID
	}
}

// recordUnbilled counts a stored event by its billing_status, and logs an
// after_close one. The other statuses are not logged: a wrong setup could
// give every event one. Call it only after the write commits.
func recordUnbilled(ctx context.Context, ev domain.UsageEvent, status string) {
	if status == "" {
		return
	}
	unbilledEvents.WithLabelValues(status).Inc()
	if status != BillingStatusAfterClose {
		return
	}
	slog.WarnContext(ctx, "usage event arrived after its period was invoiced — stored, billed on no invoice",
		"customer_id", ev.CustomerID,
		"meter_id", ev.MeterID,
		"timestamp", ev.Timestamp,
	)
}
