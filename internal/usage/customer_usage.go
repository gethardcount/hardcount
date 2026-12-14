package usage

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CustomerLookup is the narrow surface CustomerUsageService needs from
// customer.Store. Returns errs.ErrNotFound for cross-tenant IDs (RLS hides
// the row); the handler propagates that as 404 customer_not_found.
type CustomerLookup interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
}

// SubscriptionLister reads a customer's subscriptions: the active one (found
// is false when they have none), and those a window's usage is rated on.
type SubscriptionLister interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
	// ListCustomerRecordsInWindow is the active subscription and every other
	// one whose plan covered part of [from, to).
	ListCustomerRecordsInWindow(ctx context.Context, tenantID, customerID string, from, to time.Time) ([]domain.Subscription, error)
}

// PricingReader reads the plans and meters the response names.
type PricingReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
}

// UsageRater prices a subscription's usage the way billing does (ADR-130
// §10). Implemented by *billing.Engine, wired in wire.go: the rater lives
// in billing, so the customer page prices usage the way the invoice does.
type UsageRater interface {
	// RateCurrentPeriod is the subscription's current period as its close
	// would bill it now.
	RateCurrentPeriod(ctx context.Context, sub domain.Subscription) (domain.RatedSubscription, error)
	// RateWindow is an estimate over [from, to), each window priced at the
	// pin it has in the subscription's current period.
	RateWindow(ctx context.Context, sub domain.Subscription, from, to time.Time) (domain.RatedSubscription, error)
}

// CustomerUsageService composes the per-domain reads behind GET
// /v1/customers/{id}/usage: customer existence, subscription set, period
// resolution, the rater's buckets, totals and warnings.
type CustomerUsageService struct {
	usage         *Service
	customers     CustomerLookup
	subscriptions SubscriptionLister
	pricing       PricingReader
	rater         UsageRater
}

// NewCustomerUsageService wires the read-side composition. Every
// collaborator is required, the rater through SetRater.
func NewCustomerUsageService(
	usageSvc *Service,
	customers CustomerLookup,
	subscriptions SubscriptionLister,
	pricing PricingReader,
) *CustomerUsageService {
	if usageSvc == nil {
		panic("usage.NewCustomerUsageService: the usage service is required")
	}
	return &CustomerUsageService{
		usage:         usageSvc,
		customers:     customers,
		subscriptions: subscriptions,
		pricing:       pricing,
	}
}

// SetRater wires the billing rater. The engine is built after this service,
// so it is set after construction.
func (s *CustomerUsageService) SetRater(r UsageRater) { s.rater = r }

// CustomerUsagePeriod is the input window. Both From and To zero → default
// to the customer's current billing cycle. Partial bounds (one zero, one
// non-zero) are rejected with a 422 by resolvePeriod.
type CustomerUsagePeriod struct {
	From time.Time
	To   time.Time
}

// CustomerUsageResult is the response shape for GET /v1/customers/{id}/usage.
// Snake-case JSON keys, struct-tag enforced. Slices default to non-nil so
// the wire emits "[]" not "null" — clients can iterate without null guards.
type CustomerUsageResult struct {
	CustomerID    string                      `json:"customer_id"`
	Period        CustomerUsagePeriodOut      `json:"period"`
	Subscriptions []CustomerUsageSubscription `json:"subscriptions"`
	Meters        []CustomerUsageMeter        `json:"meters"`
	Totals        []CustomerUsageTotal        `json:"totals"`
	Warnings      []string                    `json:"warnings"`
	// Buckets is the daily-grain time series powering the customer-usage
	// chart. One entry per UTC day in [period.from, period.to), missing
	// days zero-filled so chart consumers don't have to gap-fill. With no
	// explicit window, a meter's quantities are read over its own
	// subscription's current period, the window its totals cover. Each
	// bucket carries per-meter quantities — the frontend stacks them or
	// flattens depending on the meter cardinality. Bucket quantities are raw
	// SUM(quantity) per meter and include usage no price matched, so they
	// need not add up to Meters[] totals, which leave the no_price row out.
	Buckets []CustomerUsageBucket `json:"buckets"`
}

// CustomerUsagePeriodOut tells the client which window the response covers
// and whether the server inferred it from the current cycle or honored an
// explicit ?from=&to=.
type CustomerUsagePeriodOut struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Source string    `json:"source"`
}

// CustomerUsageSubscription summarises one of the customer's subscriptions
// that overlapped the queried window. Plan info is denormalised so the
// dashboard renders "Plan: AI API Pro · cycle Apr 1 → May 1" without a
// follow-up call.
type CustomerUsageSubscription struct {
	ID                 string    `json:"id"`
	PlanID             string    `json:"plan_id"`
	PlanName           string    `json:"plan_name"`
	Currency           string    `json:"currency"`
	CurrentPeriodStart time.Time `json:"current_period_start"`
	CurrentPeriodEnd   time.Time `json:"current_period_end"`
}

// CustomerUsageMeter is one meter the customer's plans price, with its
// rolled-up usage and cost over the queried window. Prices carries one row
// per price that took usage, with its plan: two plans can price one meter
// differently (ADR-130 §10).
type CustomerUsageMeter struct {
	MeterID          string               `json:"meter_id"`
	EventName        string               `json:"event_name"`
	MeterName        string               `json:"meter_name"`
	Unit             string               `json:"unit"`
	Currency         string               `json:"currency"`
	TotalQuantity    decimal.Decimal      `json:"total_quantity"`
	TotalAmountCents int64                `json:"total_amount_cents"`
	Prices           []CustomerUsagePrice `json:"prices"`
}

// CustomerUsagePrice is the usage one plan price took over the window, and
// what it bills. DimensionMatch is the events the price takes; a catch-all
// price has none.
type CustomerUsagePrice struct {
	PriceID        string            `json:"price_id,omitempty"`
	PlanID         string            `json:"plan_id"`
	DimensionMatch map[string]string `json:"dimension_match,omitempty"`
	Quantity       decimal.Decimal   `json:"quantity"`
	AmountCents    int64             `json:"amount_cents"`
	// UnitAmountDecimal is the per-unit price to display (decimal cents): the
	// price's rate, the same value the invoice line shows (ADR-054), or the
	// effective amount÷qty when its windows were priced at different rates.
	UnitAmountDecimal *string `json:"unit_amount_decimal,omitempty"`
	// NoPrice marks the usage no price of the plan took: billing bills
	// nothing for it. Surfaced as a row so a mislabeled dimension value (the
	// most likely integration error on a matrix-priced meter) is visible to
	// the operator. Excluded from the meter's totals (they mirror the
	// invoice) and from the public cost dashboard.
	NoPrice bool `json:"no_price,omitempty"`
}

// CustomerUsageTotal is one currency's roll-up across all meters. We
// always emit a list (one entry per distinct currency) even when there's
// only one currency — consistent shape lets clients read totals[0] without
// branching, and lines up with /v1/* "always lists" convention.
type CustomerUsageTotal struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// CustomerUsageBucket is one UTC-day cell of the time-series. PerMeter
// is keyed by meter_id with the day's total quantity (decimal so the
// NUMERIC(38,12) storage precision round-trips). Days with no events
// are still included with PerMeter empty / zeroed so the chart renders
// continuous time without client-side gap-filling.
type CustomerUsageBucket struct {
	BucketStart time.Time                  `json:"bucket_start"`
	PerMeter    map[string]decimal.Decimal `json:"per_meter"`
}

// Get composes the customer-usage view (ADR-130 §10). Order:
//  1. Customer existence (RLS makes cross-tenant IDs return ErrNotFound).
//  2. The customer's active subscription.
//  3. Period resolution (its current cycle, or explicit ?from=&to=
//     validated for partial bounds, ordering, 1-year cap).
//  4. The subscriptions through billing's rater:
//     - with no window, the active one's current period as its close
//     would bill it now (its windows);
//     - with an explicit window, an estimate of every subscription whose
//     plan covered part of it, an ended one included, each at its
//     latest period's prices. A subscription's windows start where its
//     plan started, at or after the end of the one before, so no event
//     is rated twice; except in time an earlier release left on two
//     subscriptions, whose rows migration 00311 keeps.
//  5. Per-currency totals roll-up, warnings collection, subscription
//     summaries, and each meter's daily buckets over the period.
func (s *CustomerUsageService) Get(ctx context.Context, tenantID, customerID string, period CustomerUsagePeriod) (CustomerUsageResult, error) {
	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return CustomerUsageResult{}, errs.Required("customer_id")
	}
	if s.rater == nil {
		return CustomerUsageResult{}, fmt.Errorf("customer usage: rater not wired")
	}
	if _, err := s.customers.Get(ctx, tenantID, customerID); err != nil {
		return CustomerUsageResult{}, err
	}

	sub, found, err := s.subscriptions.ActiveByCustomer(ctx, tenantID, customerID)
	if err != nil {
		return CustomerUsageResult{}, fmt.Errorf("read the active subscription: %w", err)
	}
	var active *domain.Subscription
	if found {
		active = &sub
	}

	from, to, source, err := resolvePeriod(period, active)
	if err != nil {
		return CustomerUsageResult{}, err
	}

	var subs []domain.Subscription
	switch {
	case source == "explicit":
		if subs, err = s.subscriptions.ListCustomerRecordsInWindow(ctx, tenantID, customerID, from, to); err != nil {
			return CustomerUsageResult{}, fmt.Errorf("read the subscriptions in the window: %w", err)
		}
	case active != nil:
		subs = []domain.Subscription{sub}
	}

	var (
		warnings     []string
		rows         []domain.RatedUsage
		meterIDs     []string
		subSummaries = []CustomerUsageSubscription{}
		// rowPlans are the plans the rated rows name: each subscription's
		// plan and every plan the rater read, such as one it changed away
		// from this period, whose usage the close still bills.
		rowPlans = map[string]domain.Plan{}
	)
	for _, sub := range subs {
		plan, err := s.pricing.GetPlan(ctx, tenantID, sub.PlanID)
		if err != nil {
			return CustomerUsageResult{}, fmt.Errorf("get plan %q: %w", sub.PlanID, err)
		}
		var rated domain.RatedSubscription
		if source == "explicit" {
			rated, err = s.rater.RateWindow(ctx, sub, from, to)
		} else {
			rated, err = s.rater.RateCurrentPeriod(ctx, sub)
		}
		if err != nil {
			return CustomerUsageResult{}, fmt.Errorf("rate subscription %s: %w", sub.ID, err)
		}
		rows = append(rows, rated.Usage...)
		for _, id := range rated.MeterIDs {
			if !slices.Contains(meterIDs, id) {
				meterIDs = append(meterIDs, id)
			}
		}
		rowPlans[plan.ID] = plan
		maps.Copy(rowPlans, rated.Plans)
		subSummaries = append(subSummaries, summaryOf(sub, plan))
	}
	meters, w, err := s.composeMeters(ctx, tenantID, meterIDs, rows, rowPlans)
	if err != nil {
		return CustomerUsageResult{}, err
	}
	warnings = append(warnings, w...)

	totals, err := computeTotals(meters)
	if err != nil {
		return CustomerUsageResult{}, err
	}

	// Daily time series for the chart. Cheap relative to the rating reads —
	// single SQL pass with date_trunc + sum. On store error we degrade to an
	// empty buckets slice rather than failing the whole response: the chart
	// vanishes, the rest stays.
	buckets := []CustomerUsageBucket{}
	if len(meterIDs) > 0 {
		dailyRows, err := s.usage.AggregateDailyBuckets(ctx, tenantID, customerID, meterIDs, from, to)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("daily bucket aggregation failed: %v", err))
		} else {
			buckets = composeDailyBuckets(dailyRows, from, to)
		}
	}

	return CustomerUsageResult{
		CustomerID:    customerID,
		Period:        CustomerUsagePeriodOut{From: from, To: to, Source: source},
		Subscriptions: subSummaries,
		Meters:        meters,
		Totals:        totals,
		Warnings:      nilToEmptyStrings(warnings),
		Buckets:       buckets,
	}, nil
}

// composeDailyBuckets fills missing UTC-day buckets in [from, to) with
// empty PerMeter maps so the chart consumer gets continuous time.
// Bucket boundaries are date_trunc('day', from) inclusive through
// date_trunc('day', to) exclusive — same alignment the SQL produces.
//
// Non-empty buckets are sorted by date by virtue of the gap-fill walk;
// per-meter map insertion is order-irrelevant (frontend keys by id).
func composeDailyBuckets(rows []DailyBucketRow, from, to time.Time) []CustomerUsageBucket {
	// Index rows by truncated UTC day for O(1) lookup during the walk.
	byDay := make(map[time.Time][]DailyBucketRow, len(rows))
	for _, r := range rows {
		day := r.BucketStart.UTC().Truncate(24 * time.Hour)
		byDay[day] = append(byDay[day], r)
	}

	// Walk inclusive-from through exclusive-to one day at a time.
	start := from.UTC().Truncate(24 * time.Hour)
	end := to.UTC().Truncate(24 * time.Hour)
	if !to.UTC().Equal(end) {
		end = end.Add(24 * time.Hour) // include the partial trailing day
	}

	out := make([]CustomerUsageBucket, 0, int(end.Sub(start).Hours()/24)+1)
	for cursor := start; cursor.Before(end); cursor = cursor.Add(24 * time.Hour) {
		bucket := CustomerUsageBucket{BucketStart: cursor, PerMeter: map[string]decimal.Decimal{}}
		for _, r := range byDay[cursor] {
			bucket.PerMeter[r.MeterID] = bucket.PerMeter[r.MeterID].Add(r.Quantity)
		}
		out = append(out, bucket)
	}
	return out
}

// resolvePeriod decides the [from, to) window to query. Default is the
// active subscription's current cycle. Explicit ?from=&to= must have
// from < to and span at most one calendar year (to ≤ from + 1y).
//
// Returns a DomainError so the handler maps to 422 with the right code.
func resolvePeriod(period CustomerUsagePeriod, sub *domain.Subscription) (time.Time, time.Time, string, error) {
	hasFrom := !period.From.IsZero()
	hasTo := !period.To.IsZero()

	if hasFrom != hasTo {
		return time.Time{}, time.Time{}, "", errs.Invalid("period", "both from and to must be supplied together")
	}

	if hasFrom && hasTo {
		if !period.From.Before(period.To) {
			return time.Time{}, time.Time{}, "", errs.Invalid("period", "from must be strictly before to")
		}
		// Explicit windows are capped at one CALENDAR year (from + 1y), so
		// the LATERAL JOIN cost stays bounded — see
		// docs/dev/design/customer-usage.md. Calendar, not 365×24h: a leap
		// year (2028-01-01..2028-12-31) is one year and must be accepted.
		if period.To.After(period.From.AddDate(1, 0, 0)) {
			return time.Time{}, time.Time{}, "", errs.Invalid("period", "window must be ≤ 1 year")
		}
		return period.From, period.To, "explicit", nil
	}

	if sub == nil || sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return time.Time{}, time.Time{}, "", errs.Invalid(
			"period",
			"the customer has no plan, so no current billing period; pass ?from= and ?to= to query usage outside one",
		).WithCode("customer_has_no_plan")
	}
	return *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd, "current_billing_cycle", nil
}

// composeMeters groups the rated rows by meter, in meterIDs order, one row
// per (plan, price) with the windows of a price added together. A meter
// whose rows are on plans of two currencies is one entry per currency, in
// the order they come: amounts of two currencies are never added. A bucket
// below zero counts as 0, as on the invoice, with a warning; usage no price
// took is a no_price row outside the totals, with a warning. plans holds
// every plan a row names.
func (s *CustomerUsageService) composeMeters(ctx context.Context, tenantID string, meterIDs []string, rows []domain.RatedUsage, plans map[string]domain.Plan) ([]CustomerUsageMeter, []string, error) {
	var warnings []string
	byMeter := map[string][]domain.RatedUsage{}
	for _, r := range rows {
		byMeter[r.MeterID] = append(byMeter[r.MeterID], r)
	}
	out := make([]CustomerUsageMeter, 0, len(meterIDs))
	for _, meterID := range meterIDs {
		meter, err := s.pricing.GetMeter(ctx, tenantID, meterID)
		if err != nil {
			return nil, nil, fmt.Errorf("get meter %q: %w", meterID, err)
		}
		newEntry := func(currency string) CustomerUsageMeter {
			return CustomerUsageMeter{
				MeterID:   meter.ID,
				EventName: meter.EventName,
				MeterName: meter.Name,
				Unit:      meter.Unit,
				Currency:  currency,
				Prices:    []CustomerUsagePrice{},
			}
		}
		first := len(out)
		entryOf := map[string]int{} // currency → index in out
		type key struct{ plan, price string }
		index := map[key]int{}
		for _, r := range byMeter[meterID] {
			if r.BelowZero {
				warnings = append(warnings, fmt.Sprintf("meter %q: usage below zero (%s) after corrections — counted as 0, as on the invoice", meter.EventName, r.Quantity.String()))
				continue
			}
			plan, ok := plans[r.PlanID]
			if !ok {
				return nil, nil, fmt.Errorf("meter %q: rated usage names plan %q, which the rater did not return", meter.EventName, r.PlanID)
			}
			e, ok := entryOf[plan.Currency]
			if !ok {
				e = len(out)
				entryOf[plan.Currency] = e
				out = append(out, newEntry(plan.Currency))
			}
			m := &out[e]
			k := key{plan: r.PlanID, price: r.PriceID}
			i, ok := index[k]
			if !ok {
				i = len(m.Prices)
				index[k] = i
				m.Prices = append(m.Prices, CustomerUsagePrice{
					PriceID: r.PriceID, PlanID: r.PlanID, DimensionMatch: r.DimensionMatch, NoPrice: r.PriceID == "",
				})
			}
			p := &m.Prices[i]
			p.Quantity = p.Quantity.Add(r.Quantity)
			if p.AmountCents, err = domain.SumCents(p.AmountCents, r.AmountCents); err != nil {
				return nil, nil, fmt.Errorf("meter %q price total: %w", meter.EventName, err)
			}
			if r.PriceID == "" {
				continue
			}
			m.TotalQuantity = m.TotalQuantity.Add(r.Quantity)
			if m.TotalAmountCents, err = domain.SumCents(m.TotalAmountCents, r.AmountCents); err != nil {
				return nil, nil, fmt.Errorf("meter %q total: %w", meter.EventName, err)
			}
		}
		if len(out) == first {
			out = append(out, newEntry(""))
		}
		for _, m := range out[first:] {
			for i := range m.Prices {
				p := &m.Prices[i]
				if p.NoPrice {
					warnings = append(warnings, fmt.Sprintf("meter %q has usage that matches no price of plan %q — not billed (see the no_price row)", meter.EventName, plans[p.PlanID].Name))
					continue
				}
				unit := unitAmountOf(byMeter[meterID], p.PlanID, p.PriceID, p.AmountCents, p.Quantity)
				p.UnitAmountDecimal = &unit
			}
		}
	}
	return out, warnings, nil
}

// unitAmountOf is the display rate of one price row: the price's rate when
// every window of it was priced at the same one, else the effective amount
// over the quantity.
func unitAmountOf(rows []domain.RatedUsage, planID, priceID string, amount int64, qty decimal.Decimal) string {
	var rate *decimal.Decimal
	for _, r := range rows {
		if r.PlanID != planID || r.PriceID != priceID || r.BelowZero {
			continue
		}
		if rate == nil {
			v := r.UnitAmountDecimal
			rate = &v
			continue
		}
		if !rate.Equal(r.UnitAmountDecimal) {
			return domain.EffectiveUnitAmountDecimalFor(amount, qty).String()
		}
	}
	if rate == nil {
		return domain.EffectiveUnitAmountDecimalFor(amount, qty).String()
	}
	return rate.String()
}

// summaryOf is the response's entry for sub on plan.
func summaryOf(sub domain.Subscription, plan domain.Plan) CustomerUsageSubscription {
	out := CustomerUsageSubscription{ID: sub.ID, PlanID: plan.ID, PlanName: plan.Name, Currency: plan.Currency}
	if sub.CurrentBillingPeriodStart != nil {
		out.CurrentPeriodStart = *sub.CurrentBillingPeriodStart
	}
	if sub.CurrentBillingPeriodEnd != nil {
		out.CurrentPeriodEnd = *sub.CurrentBillingPeriodEnd
	}
	return out
}

// computeTotals groups each meter's amount by its currency, the plan's,
// and emits one bucket per distinct currency. Order is insertion-stable
// (first currency seen wins position 0) so the response is deterministic
// across calls.
func computeTotals(meters []CustomerUsageMeter) ([]CustomerUsageTotal, error) {
	bucket := map[string]int64{}
	var order []string
	for _, m := range meters {
		if m.Currency == "" {
			continue
		}
		if _, ok := bucket[m.Currency]; !ok {
			order = append(order, m.Currency)
		}
		sum, err := domain.SumCents(bucket[m.Currency], m.TotalAmountCents)
		if err != nil {
			return nil, fmt.Errorf("usage total in %s: %w", m.Currency, err)
		}
		bucket[m.Currency] = sum
	}
	out := make([]CustomerUsageTotal, 0, len(order))
	for _, cur := range order {
		out = append(out, CustomerUsageTotal{Currency: cur, AmountCents: bucket[cur]})
	}
	return out, nil
}

func nilToEmptyStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
