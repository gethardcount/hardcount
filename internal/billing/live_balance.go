package billing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// CreditBalanceReader reads, per currency, the credit a customer can spend
// right now and what their issued invoices still have to draw from it. The
// first is the ledger sum, less what is left of any grant that is past its
// expiry but has not been written off by the expiry sweep yet: a draw skips
// such a grant, so counting it would promise credit no invoice can use.
// Implemented by *credit.Service.
type CreditBalanceReader interface {
	SpendableCredit(ctx context.Context, tenantID, customerID string) (map[string]domain.SpendableCredit, error)
}

// ActiveSubscriptionReader reads a customer's active subscription; found is
// false when there is none. Implemented by *subscription.PostgresStore.
type ActiveSubscriptionReader interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
}

// SetLiveBalanceReaders wires the two reads LiveCreditBalance composes.
// Required by the boot wiring check.
func (e *Engine) SetLiveBalanceReaders(credits CreditBalanceReader, subs ActiveSubscriptionReader) {
	e.creditBalances = credits
	e.customerSubs = subs
}

// LiveCreditBalance computes a customer's live credit figure, per currency
// (ADR-129). Every reader of the figure calls it, the gate through
// InvoicedCredit, so no two disagree. In each currency:
//
//	left = spendable balance - waiting for credit - unbilled usage
//	estimated remaining = max(left, 0), past zero = max(-left, 0)
//
// Waiting for credit is what usage invoices, draft or issued, still have to
// draw. The billing run draws it from the balance, or from credit added later
// when the balance falls short.
//
// Unbilled usage is what the period close would bill for usage if the
// customer's active subscription closed now: over its current period, with
// the per-meter windows and prices the close uses (unbilledUsageCents). It
// lives in the engine because the figure is right only while it prices
// usage the way the close does.
//
// The unbilled usage counts in the currency the close invoice will be issued
// in (Engine.invoiceCurrency, which sets that currency), so it is set against
// the credit that invoice can draw. The result lists the ledger's currencies,
// those a usage invoice waits in, and that one, sorted.
//
// It leaves out a grant that expires before the period closes (spendable now,
// but gone when the close draws credit), so the figure can read high. Tax is
// not left out: a usage invoice carries none.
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
	out, _, err := e.liveCredit(ctx, tenantID, customerID)
	return out, err
}

// InvoicedCredit is LiveCreditBalance's entry in the currency the customer's
// close invoice is issued in, the one whose credit it draws. false: no active
// subscription, so no invoice. The gate (GET /v1/gate) refuses on it.
//
// Its reads are separate transactions, as LiveCreditBalance's are: the gate
// reads the customer's marks before and after, and a period that closed in
// between makes it read again.
func (e *Engine) InvoicedCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveCurrency, bool, error) {
	out, invoiced, err := e.liveCredit(ctx, tenantID, customerID)
	if err != nil || invoiced == "" {
		return domain.CreditLiveCurrency{}, false, err
	}
	for _, b := range out.Balances {
		if b.Currency == invoiced {
			return b, true, nil
		}
	}
	return domain.CreditLiveCurrency{}, false, fmt.Errorf("invoiced credit: no entry in %s", invoiced)
}

// liveCredit is LiveCreditBalance, and the currency the close invoice is
// issued in: "" with no active subscription. The credit is read before the
// usage, which the gate's test of a period closing between them relies on.
func (e *Engine) liveCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, string, error) {
	if e.creditBalances == nil || e.customerSubs == nil {
		return domain.CreditLiveBalance{}, "", fmt.Errorf("live credit balance: readers not wired")
	}
	credits, err := e.creditBalances.SpendableCredit(ctx, tenantID, customerID)
	if err != nil {
		return domain.CreditLiveBalance{}, "", fmt.Errorf("live credit balance: read balance: %w", err)
	}
	u, err := e.unbilled(ctx, tenantID, customerID)
	if err != nil {
		return domain.CreditLiveBalance{}, "", err
	}
	currencies := slices.Collect(maps.Keys(credits))
	if _, ok := credits[u.currency]; u.found && !ok {
		currencies = append(currencies, u.currency)
	}
	sort.Strings(currencies)
	out := domain.CreditLiveBalance{
		CustomerID: customerID,
		Balances:   make([]domain.CreditLiveCurrency, 0, len(currencies)),
		ComputedAt: e.clock.Now(ctx),
	}
	for _, c := range currencies {
		live, err := liveCurrency(c, credits[c], u.in(c))
		if err != nil {
			return domain.CreditLiveBalance{}, "", err
		}
		out.Balances = append(out.Balances, live)
	}
	return out, u.currency, nil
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
	sub, found, err := e.customerSubs.ActiveByCustomer(ctx, tenantID, customerID)
	if err != nil {
		return unbilledUsage{}, fmt.Errorf("live credit balance: read the active subscription: %w", err)
	}
	if !found {
		return unbilledUsage{}, nil
	}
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

// liveCurrency is the live position in one currency: the balance less what
// waits for credit and the unbilled usage. What is left above zero is the
// estimate, and below zero how far past zero the customer has gone, which
// their next credit pays first.
func liveCurrency(currency string, credit domain.SpendableCredit, unbilled int64) (domain.CreditLiveCurrency, error) {
	left, err := subCents(credit.BalanceCents, credit.WaitingForCreditCents)
	if err == nil {
		left, err = subCents(left, unbilled)
	}
	var pastZero int64
	if err == nil && left < 0 {
		pastZero, err = subCents(0, left)
	}
	if err != nil {
		return domain.CreditLiveCurrency{}, fmt.Errorf("live credit balance: remaining in %s: %w", currency, err)
	}
	return domain.CreditLiveCurrency{
		Currency:                currency,
		BalanceCents:            credit.BalanceCents,
		WaitingForCreditCents:   credit.WaitingForCreditCents,
		UnbilledUsageCents:      unbilled,
		EstimatedRemainingCents: max(left, 0),
		PastZeroCents:           pastZero,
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
	plans, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return currentPeriod{}, err
	}
	// No period (old data, which a doctor check flags): no usage to rate, but
	// the plan still names the currency the live credit figure is in.
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return currentPeriod{planCurrency: plans[sub.PlanID].Currency}, nil
	}
	periodStart, periodEnd := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd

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
