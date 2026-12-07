package billing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// CreditBalanceReader reads the credit a customer can spend right now, per
// currency: the ledger sum, less what is left of any grant that is past its
// expiry but has not been written off by the expiry sweep yet. A draw skips
// such a grant, so counting it would promise credit no invoice can use.
// Implemented by *credit.Service.
type CreditBalanceReader interface {
	SpendableBalance(ctx context.Context, tenantID, customerID string) (map[string]int64, error)
	// BalanceAfterDraws is that, less what issued invoices still have to draw.
	BalanceAfterDraws(ctx context.Context, tenantID, customerID string) (map[string]int64, error)
}

// CustomerSubscriptionLister lists a customer's subscriptions. Implemented by
// *subscription.PostgresStore.
type CustomerSubscriptionLister interface {
	List(ctx context.Context, filter subscription.ListFilter) ([]domain.Subscription, int, error)
}

// SetLiveBalanceReaders wires the two reads LiveCreditBalance composes.
// Required by the boot wiring check.
func (e *Engine) SetLiveBalanceReaders(credits CreditBalanceReader, subs CustomerSubscriptionLister) {
	e.creditBalances = credits
	e.customerSubs = subs
}

// LiveCreditBalance computes a customer's live credit figure, per currency
// (ADR-129). Every reader of the figure calls it, so no two disagree. In
// each currency:
//
//	estimated remaining = max(spendable balance - unbilled usage, 0)
//
// Unbilled usage is what the period close would bill for usage if the
// customer's active subscription closed now: over its current period, with
// the per-meter windows and prices the close uses (unbilledUsageCents). It
// lives in the engine because the figure is right only while it prices
// usage the way the close does.
//
// The unbilled usage counts in the currency the close invoice will be issued
// in (Engine.invoiceCurrency, which sets that currency), so it is set against
// the credit that invoice can draw. The result lists the ledger's currencies
// and that one, sorted.
//
// It leaves out these, so the figure can read high: tax, amounts due on
// unpaid invoices, and a grant that expires before the period closes
// (spendable now, but gone when the close draws credit).
//
// The reads are separate transactions: the balance, the subscription, then
// its billing intervals and per meter its usage. A period
// close that commits between them can make one answer wrong. For example,
// the balance is read before the close's invoice draws on it, and the usage
// after the close moved the period on: the closed period's usage is in
// neither, so the figure reads high. Nothing is stored, so the next read is
// right. A caller that stores the figure, or acts when it crosses a level,
// must close that gap first.
//
// Cost: one usage aggregation per meter window, each a scan of that
// customer's events in the window. Callers poll and cache; this is
// not a per-request check.
func (e *Engine) LiveCreditBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error) {
	if e.creditBalances == nil || e.customerSubs == nil {
		return domain.CreditLiveBalance{}, fmt.Errorf("live credit balance: readers not wired")
	}
	balances, err := e.creditBalances.SpendableBalance(ctx, tenantID, customerID)
	if err != nil {
		return domain.CreditLiveBalance{}, fmt.Errorf("live credit balance: read balance: %w", err)
	}
	u, err := e.unbilled(ctx, tenantID, customerID)
	if err != nil {
		return domain.CreditLiveBalance{}, err
	}
	currencies := slices.Collect(maps.Keys(balances))
	if _, ok := balances[u.currency]; u.found && !ok {
		currencies = append(currencies, u.currency)
	}
	sort.Strings(currencies)
	out := domain.CreditLiveBalance{
		CustomerID: customerID,
		Balances:   make([]domain.CreditLiveCurrency, 0, len(currencies)),
		ComputedAt: e.clock.Now(ctx),
	}
	for _, c := range currencies {
		live, err := liveCurrency(c, balances[c], u.in(c))
		if err != nil {
			return domain.CreditLiveBalance{}, err
		}
		out.Balances = append(out.Balances, live)
	}
	return out, nil
}

// InvoicedCredit is what is left of the customer's credit in the currency their
// close invoice is issued in, the one whose credit it draws, less what their
// issued invoices still have to draw. false: no active subscription, so no
// invoice. The gate (GET /v1/gate) refuses on it.
//
// Its reads are separate transactions, as LiveCreditBalance's are: the gate
// reads the customer's marks before and after, and a period that closed in
// between makes it read again.
func (e *Engine) InvoicedCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveCurrency, bool, error) {
	if e.creditBalances == nil || e.customerSubs == nil {
		return domain.CreditLiveCurrency{}, false, fmt.Errorf("invoiced credit: readers not wired")
	}
	balances, err := e.creditBalances.BalanceAfterDraws(ctx, tenantID, customerID)
	if err != nil {
		return domain.CreditLiveCurrency{}, false, fmt.Errorf("invoiced credit: read balance: %w", err)
	}
	u, err := e.unbilled(ctx, tenantID, customerID)
	if err != nil || !u.found {
		return domain.CreditLiveCurrency{}, false, err
	}
	live, err := liveCurrency(u.currency, balances[u.currency], u.cents)
	if err != nil {
		return domain.CreditLiveCurrency{}, false, err
	}
	return live, true, nil
}

// unbilledUsage is the unbilled usage of the customer's active subscription,
// in the currency its close invoice is issued in. found is false when the
// customer has no active subscription.
type unbilledUsage struct {
	found    bool
	currency string
	cents    int64
}

// in is the unbilled usage in currency, 0 when it is in another one.
func (u unbilledUsage) in(currency string) int64 {
	if u.found && u.currency == currency {
		return u.cents
	}
	return 0
}

// unbilled reads the customer's active subscription and its unbilled usage.
// A customer has at most one (migration 00283's unique index).
func (e *Engine) unbilled(ctx context.Context, tenantID, customerID string) (unbilledUsage, error) {
	subs, _, err := e.customerSubs.List(ctx, subscription.ListFilter{
		TenantID:   tenantID,
		CustomerID: customerID,
		Status:     string(domain.SubscriptionActive),
		Limit:      1,
	})
	if err != nil {
		return unbilledUsage{}, fmt.Errorf("live credit balance: read the active subscription: %w", err)
	}
	if len(subs) == 0 {
		return unbilledUsage{}, nil
	}
	sub := subs[0]
	cents, planCurrency, err := e.unbilledUsageCents(ctx, sub)
	if err != nil {
		return unbilledUsage{}, fmt.Errorf("live credit balance: subscription %s: %w", sub.ID, err)
	}
	currency, err := e.invoiceCurrency(ctx, sub, planCurrency)
	if err != nil {
		return unbilledUsage{}, fmt.Errorf("live credit balance: subscription %s currency: %w", sub.ID, err)
	}
	return unbilledUsage{found: true, currency: strings.ToUpper(currency), cents: cents}, nil
}

// liveCurrency is the live position in one currency. The unbilled usage comes
// off the balance, floored at 0: usage past it is invoiced, not taken from
// credit. unbilled sums priced usage amounts, so it is never negative.
func liveCurrency(currency string, balance, unbilled int64) (domain.CreditLiveCurrency, error) {
	remaining, err := addCents(balance, -unbilled)
	if err != nil {
		return domain.CreditLiveCurrency{}, fmt.Errorf("live credit balance: remaining in %s: %w", currency, err)
	}
	return domain.CreditLiveCurrency{
		Currency:                currency,
		BalanceCents:            balance,
		UnbilledUsageCents:      unbilled,
		EstimatedRemainingCents: max(remaining, 0),
	}, nil
}

// unbilledUsageCents sums the usage amounts the period close would bill for
// this subscription's current period: each usage bucket (the usage one price
// of a meter took over one window) that rateCurrentPeriod priced. A bucket
// no price takes, or one below zero, bills nothing and is left out.
//
// It also returns the currency of the subscription's plan, the input
// Engine.invoiceCurrency takes to name the close invoice's currency.
func (e *Engine) unbilledUsageCents(ctx context.Context, sub domain.Subscription) (int64, string, error) {
	cp, err := e.rateCurrentPeriod(ctx, sub)
	if err != nil {
		return 0, "", err
	}
	var total int64
	for _, b := range cp.buckets {
		if b.priced {
			if total, err = addCents(total, b.amount); err != nil {
				return 0, "", fmt.Errorf("unbilled usage: %w", err)
			}
		}
	}
	return total, cp.planCurrency, nil
}

// currentPeriod is a subscription's current period rated as its close would
// bill it now.
type currentPeriod struct {
	buckets      []ratedBucket
	plans        map[string]domain.Plan
	planCurrency string
	// meterIDs are the meters the period's plans price, each plan's prices
	// read at its pin (the instant a plan's prices are read at for a period).
	meterIDs []string
}

// rateCurrentPeriod rates the usage of this subscription's current period
// the way buildLineItems will. Each meter is rated over the windows a plan
// pricing it was on the subscription (meterUsageIntervals, which the close
// uses too). Each window is priced by its own plan's prices, read at the
// plan's pin: the instant a plan's prices are read at for the period
// (pinsOf). So after a mid-period plan change, each plan prices the usage
// of its own part of the period. A window starts at its stretch's start, or
// at the latest instant strictly inside the stretch at which another
// subscription of the customer stopped billing the meter (usageFloors.start).
//
// Usage is aggregated per customer and meter, with no subscription key, the
// same as the close. A customer has one active subscription (migration
// 00283), so no other subscription bills the same events now.
func (e *Engine) rateCurrentPeriod(ctx context.Context, sub domain.Subscription) (currentPeriod, error) {
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return currentPeriod{}, nil
	}
	periodStart, periodEnd := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd

	plans, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return currentPeriod{}, err
	}
	stretches, err := e.periodStretches(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return currentPeriod{}, fmt.Errorf("resolve segments: %w", err)
	}
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return currentPeriod{}, err
	}
	src := e.prices()
	pins := pinsOf(sub, stretches, periodStart)
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return currentPeriod{}, err
	}
	meters, err := e.readMeters(ctx, sub.TenantID, planMeters)
	if err != nil {
		return currentPeriod{}, err
	}
	floors, err := e.loadUsageFloors(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return currentPeriod{}, err
	}
	r := rater{
		prices: closeMeters{PriceSource: src, meters: meters},
		reads:  claimReads{usage: e.usage, tenantID: sub.TenantID, customerID: sub.CustomerID},
		site: rateSite{preview: func(w rateWindow, err error) error {
			return fmt.Errorf("rate meter %s [%v, %v): %w", w.meterID, w.iv.start, w.iv.end, err)
		}},
		pins:     pins,
		tenantID: sub.TenantID,
	}
	buckets, err := r.rateUsageWindows(ctx, rateWindows(meterUsageIntervals(stretches, planMeters, floors)))
	if err != nil {
		return currentPeriod{}, err
	}
	return currentPeriod{buckets: buckets, plans: plans, planCurrency: plans[sub.PlanID].Currency, meterIDs: meterSet(planMeters)}, nil
}

// subscriptionPlan reads sub's plan into a new plan map, which a rating
// fills with the plans only a stretch carries (hydrateSegmentPlans). A
// subscription with no plan (canceled before any was set) gives an empty
// map.
func (e *Engine) subscriptionPlan(ctx context.Context, sub domain.Subscription) (map[string]domain.Plan, error) {
	plans := map[string]domain.Plan{}
	if sub.PlanID == "" {
		return plans, nil
	}
	plan, err := e.pricing.GetPlan(ctx, sub.TenantID, sub.PlanID)
	if err != nil {
		return nil, fmt.Errorf("get plan %s: %w", sub.PlanID, err)
	}
	plans[sub.PlanID] = plan
	return plans, nil
}
