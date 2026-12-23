package usage

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CustomerLookup reads a customer. It returns errs.ErrNotFound for another
// tenant's customer too.
type CustomerLookup interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
}

// SubscriptionLister reads a customer's subscriptions.
type SubscriptionLister interface {
	// ActiveByCustomer returns the active subscription, or false when there is
	// none.
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
	// ListCustomerRecordsInWindow returns the subscriptions whose plan
	// covered part of [from, to), and the active one.
	ListCustomerRecordsInWindow(ctx context.Context, tenantID, customerID string, from, to time.Time) ([]domain.Subscription, error)
}

// PricingReader reads the plans and meters the response names.
type PricingReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
}

// UsageRater prices a subscription's usage as billing does, so this page and
// the invoice agree. *billing.Engine implements it.
type UsageRater interface {
	// RateCurrentPeriod prices the current period as an invoice built now
	// would.
	RateCurrentPeriod(ctx context.Context, sub domain.Subscription) (domain.RatedSubscription, error)
	// RateWindow estimates [from, to), using the prices of the subscription's
	// current period.
	RateWindow(ctx context.Context, sub domain.Subscription, from, to time.Time) (domain.RatedSubscription, error)
}

// CustomerUsageService answers GET /v1/customers/{id}/usage: a customer's
// usage and what it costs over a period.
type CustomerUsageService struct {
	usage         *Service
	customers     CustomerLookup
	subscriptions SubscriptionLister
	pricing       PricingReader
	rater         UsageRater
}

// NewCustomerUsageService needs every argument. Call SetRater before serving.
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

// SetRater sets the rater. It is a setter because the billing engine is built
// later.
func (s *CustomerUsageService) SetRater(r UsageRater) { s.rater = r }

// CustomerUsagePeriod is the period asked for. With both zero, it is the
// customer's current billing period. With only one zero, it is refused with a
// 422.
type CustomerUsagePeriod struct {
	From time.Time
	To   time.Time
}

// CustomerUsageResult is the answer to GET /v1/customers/{id}/usage. Its
// lists are never null.
type CustomerUsageResult struct {
	CustomerID    string                      `json:"customer_id"`
	Period        CustomerUsagePeriodOut      `json:"period"`
	Subscriptions []CustomerUsageSubscription `json:"subscriptions"`
	Meters        []CustomerUsageMeter        `json:"meters"`
	Totals        []CustomerUsageTotal        `json:"totals"`
	Warnings      []string                    `json:"warnings"`
	// Buckets has one entry for each UTC day of the period, days without
	// usage included. The quantities include usage no price bills, so they
	// can add up to more than the totals in Meters.
	Buckets []CustomerUsageBucket `json:"buckets"`
}

// CustomerUsagePeriodOut is the period the answer covers. Source says whether
// the request named it ("explicit") or it is the current billing period
// ("current_billing_cycle").
type CustomerUsagePeriodOut struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Source string    `json:"source"`
}

// CustomerUsageSubscription is one of the subscriptions the usage was priced
// on, with its plan's name and currency.
type CustomerUsageSubscription struct {
	ID                 string    `json:"id"`
	PlanID             string    `json:"plan_id"`
	PlanName           string    `json:"plan_name"`
	Currency           string    `json:"currency"`
	CurrentPeriodStart time.Time `json:"current_period_start"`
	CurrentPeriodEnd   time.Time `json:"current_period_end"`
}

// CustomerUsageMeter is the usage and cost of one meter over the period.
// Prices has one row for each plan and price that took usage.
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

// CustomerUsagePrice is the usage one price took and what it costs.
// DimensionMatch is the labels an event needs for this price; a price that
// takes every event has none.
type CustomerUsagePrice struct {
	PriceID        string            `json:"price_id,omitempty"`
	PlanID         string            `json:"plan_id"`
	DimensionMatch map[string]string `json:"dimension_match,omitempty"`
	Quantity       decimal.Decimal   `json:"quantity"`
	AmountCents    int64             `json:"amount_cents"`
	// UnitAmountDecimal is the price per unit to show, in cents: the rate on
	// the invoice line, or amount ÷ quantity when the rate changed during the
	// period.
	UnitAmountDecimal *string `json:"unit_amount_decimal,omitempty"`
	// NoPrice marks usage that no price of the plan takes, so nothing bills
	// it. It is shown so the seller can find a mislabeled event, and it is
	// left out of the meter's totals.
	NoPrice bool `json:"no_price,omitempty"`
}

// CustomerUsageTotal is the cost of all meters in one currency.
type CustomerUsageTotal struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// CustomerUsageBucket is one UTC day's quantity for each meter, by meter ID.
// A day without usage has an empty PerMeter.
type CustomerUsageBucket struct {
	BucketStart time.Time                  `json:"bucket_start"`
	PerMeter    map[string]decimal.Decimal `json:"per_meter"`
}

// Get returns the customer's usage and what it costs, priced by billing's
// rater.
//
// With no period, it is the active subscription's current period, as an
// invoice built now would bill it. With one, it is an estimate over every
// subscription whose plan covered part of it, ended ones included, each at
// the prices of its latest period.
//
// Each event is priced on one subscription, because a plan starts at or after
// the end of the one before. Records from an old release that overlap
// (migration 00311 keeps them) are the exception.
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
		// rowPlans holds the plans the priced rows name, by ID.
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

	// Read the daily quantities for the chart. If that fails, answer without
	// them and add a warning: the rest is still right.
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

// composeDailyBuckets returns one bucket for each UTC day that [from, to)
// touches, in order. A day with no rows gets an empty one.
func composeDailyBuckets(rows []DailyBucketRow, from, to time.Time) []CustomerUsageBucket {
	byDay := make(map[time.Time][]DailyBucketRow, len(rows))
	for _, r := range rows {
		day := r.BucketStart.UTC().Truncate(24 * time.Hour)
		byDay[day] = append(byDay[day], r)
	}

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

// resolvePeriod returns the period to read: the one asked for, or the
// subscription's current one. A period asked for must have both ends, from
// before to, and span at most a year.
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
		// Limit the period to one calendar year, so the read stays bounded.
		// Not 365 days: a leap year must be accepted.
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

// composeMeters adds the priced rows up into one entry for each meter, in
// meterIDs order, with one row for each plan and price. plans holds every
// plan a row names.
//   - A meter priced in two currencies gets one entry for each. Two
//     currencies are never added.
//   - A quantity below zero counts as 0, as on the invoice, and adds a
//     warning.
//   - Usage no price takes is a no_price row outside the totals, and adds a
//     warning.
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
		// index holds a row's place in its entry's Prices. The key needs no
		// currency: a plan has one, so all its rows go to one entry.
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

// unitAmountOf is the price per unit to show for one price: its rate, or
// amount ÷ quantity when the rate changed during the period.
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

// computeTotals adds the meters up by currency, in the order the currencies
// first appear.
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
