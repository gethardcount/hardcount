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

// CreditBalanceReader reads, for each currency, the credit a customer can use
// now, and what their invoices still have to draw from it. Credit of an
// expired grant is left out even before the billing job writes it off, because
// no invoice can use it. *credit.Service implements it.
type CreditBalanceReader interface {
	SpendableCredit(ctx context.Context, tenantID, customerID string) (map[string]domain.SpendableCredit, error)
}

// ActiveSubscriptionReader reads a customer's active subscription, or returns
// false when there is none. *subscription.PostgresStore implements it.
type ActiveSubscriptionReader interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (sub domain.Subscription, found bool, err error)
}

// SetLiveBalanceReaders sets what LiveCreditBalance reads. Required.
func (e *Engine) SetLiveBalanceReaders(credits CreditBalanceReader, subs ActiveSubscriptionReader) {
	e.creditBalances = credits
	e.customerSubs = subs
}

// LiveCreditBalance returns what is left of a customer's credit, in each
// currency, counting the usage not yet invoiced. Everything that shows this
// figure must call it, so no two disagree.
//
//	left = usable balance - waiting for credit - unbilled usage
//	estimated remaining = max(left, 0), past zero = max(-left, 0)
//
// Waiting for credit is what issued usage invoices still have to draw.
// Unbilled usage is what the period's invoice would bill if it were written
// now (unbilledUsageCents). It counts only in that invoice's currency.
//
// The figure can be too high in two cases:
//
//   - A grant expires before the period ends. It counts now, but the invoice
//     will not draw it.
//   - A period closes during the reads, which are separate transactions. Its
//     usage can then be in neither part. The next read is right. A caller that
//     saves the figure, or acts when it crosses a level, must handle this.
//
// It adds up the period's usage for every meter, which is slow. Do not call it
// on every request.
func (e *Engine) LiveCreditBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error) {
	out, _, err := e.liveCredit(ctx, tenantID, customerID)
	return out, err
}

// InvoicedCredit is LiveCreditBalance in the one currency the customer is
// invoiced in. Package gate and the credit_warning job use it. It returns
// false when there is no active subscription, and so no invoice to come.
//
// A period that closes during the reads can make it too high. Its callers read
// what the customer's figure depends on before and after, and ask again if
// that changed.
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

// liveCredit is LiveCreditBalance, and the currency the customer is invoiced
// in, "" without an active subscription. Keep reading the credit before the
// usage: package gate's check for a period that closed in between depends on
// it.
func (e *Engine) liveCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, string, error) {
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
// in the currency it will be invoiced in. found is false when there is no
// subscription.
type unbilledUsage struct {
	found    bool
	currency string
	cents    int64
}

// in returns the unbilled usage in currency, 0 for any other.
func (u unbilledUsage) in(currency string) int64 {
	if u.found && u.currency == currency {
		return u.cents
	}
	return 0
}

// unbilled reads the unbilled usage of the customer's active subscription.
// They have one at most.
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

// liveCurrency works out the figure in one currency (LiveCreditBalance). Their
// next credit pays what is past zero first.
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

// unbilledUsageCents returns what the current period's invoice would bill now,
// and the currency of the plan. Usage no price takes, or below zero, bills
// nothing.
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

// currentPeriod is a subscription's current period, priced as its invoice
// would be now.
type currentPeriod struct {
	buckets      []ratedBucket
	planCurrency string
	// meterIDs are the meters the plan prices in the period.
	meterIDs []string
}

// rateCurrentPeriod prices sub's current period as its invoice would be now.
// Usage is stored by customer and not by subscription, which is safe because a
// customer has one active subscription.
func (e *Engine) rateCurrentPeriod(ctx context.Context, sub domain.Subscription) (currentPeriod, error) {
	plan, err := e.subscriptionPlan(ctx, sub)
	if err != nil {
		return currentPeriod{}, err
	}
	// Only old data has no period. There is no usage to price, but the plan
	// still gives the currency.
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return currentPeriod{planCurrency: plan.Currency}, nil
	}
	periodStart, periodEnd := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd

	rd, err := e.readPeriod(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return currentPeriod{}, err
	}
	meters, err := e.readMeters(ctx, sub.TenantID, rd.meters)
	if err != nil {
		return currentPeriod{}, err
	}
	r := rater{
		prices: closeMeters{PriceSource: rd.src, meters: meters},
		usage:  e.usage, customerID: sub.CustomerID,
		site: rateSite{estimate: func(w meterWindow, err error) error {
			return fmt.Errorf("rate meter %s [%v, %v): %w", w.meterID, w.iv.start, w.iv.end, err)
		}},
		pin:      rd.pin,
		tenantID: sub.TenantID,
	}
	buckets, err := r.rateUsageWindows(ctx, rd.windows)
	if err != nil {
		return currentPeriod{}, err
	}
	return currentPeriod{buckets: buckets, planCurrency: plan.Currency, meterIDs: rd.meters}, nil
}

// subscriptionPlan reads sub's plan. An old subscription can have none, which
// gives an empty plan.
func (e *Engine) subscriptionPlan(ctx context.Context, sub domain.Subscription) (domain.Plan, error) {
	if sub.PlanID == "" {
		return domain.Plan{}, nil
	}
	plan, err := e.pricing.GetPlan(ctx, sub.TenantID, sub.PlanID)
	if err != nil {
		return domain.Plan{}, fmt.Errorf("get plan %s: %w", sub.PlanID, err)
	}
	return plan, nil
}
