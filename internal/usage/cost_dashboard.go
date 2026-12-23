package usage

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CostDashboardAssembler builds the public cost page, GET
// /v1/public/cost-dashboard/{token}: it finds the customer the token belongs
// to, and returns their usage and credit without the seller's internal data.
type CostDashboardAssembler struct {
	customers     CustomerTokenLookup
	usageService  *CustomerUsageService
	subscriptions SubscriptionLister
	credits       CostDashboardCreditReader
	live          CostDashboardLiveBalance
	purchases     CostDashboardPurchases
}

// CostDashboardPurchases says what the customer can buy from their cost page,
// or nil for nothing. internal/api implements it with the checks the purchase
// itself makes (invoice.Service.CustomerTopupOfferFor).
type CostDashboardPurchases interface {
	PurchaseOffer(ctx context.Context, tenantID, customerID string) (*CostDashboardPurchase, error)
}

// SetPurchases sets the reader of what can be bought. It is a setter because
// the invoice service is built later.
func (a *CostDashboardAssembler) SetPurchases(p CostDashboardPurchases) { a.purchases = p }

// CostDashboardLiveBalance computes the customer's live credit. It is the
// function behind GET /v1/credits/balance/{id}/live, so the page and the API
// show the same numbers.
type CostDashboardLiveBalance interface {
	LiveCreditBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error)
}

// SetLiveBalanceReader sets the reader of the live credit. It is a setter
// because the billing engine is built later.
func (a *CostDashboardAssembler) SetLiveBalanceReader(r CostDashboardLiveBalance) { a.live = r }

// CostDashboardCreditReader reads a customer's credit, one entry for each
// currency they hold it in. An adapter in internal/api implements it, so this
// package does not import credit. It fills Currency, BalanceCents and the
// commit and promotional amounts.
type CostDashboardCreditReader interface {
	CreditSummary(ctx context.Context, tenantID, customerID string) ([]CostDashboardCredits, error)
}

// CustomerTokenLookup finds a customer by the token of their cost page. The
// token is the credential, so no tenant is known yet and the lookup runs
// outside row-level security.
type CustomerTokenLookup interface {
	GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error)
}

// NewCostDashboardAssembler needs all four dependencies. Call
// SetLiveBalanceReader and SetPurchases before serving.
func NewCostDashboardAssembler(customers CustomerTokenLookup, usageSvc *CustomerUsageService, subs SubscriptionLister, credits CostDashboardCreditReader) *CostDashboardAssembler {
	if usageSvc == nil {
		panic("usage.NewCostDashboardAssembler: the customer usage service is required")
	}
	return &CostDashboardAssembler{
		customers:     customers,
		usageService:  usageSvc,
		subscriptions: subs,
		credits:       credits,
	}
}

// CostDashboardProjection is the answer to GET
// /v1/public/cost-dashboard/{token}. Anyone with the link can read it, so it
// must never hold:
//   - the customer's email, name, external ID or metadata;
//   - their billing profile: legal name, address, tax ID;
//   - the warnings of CustomerUsageService, which are for the seller;
//   - plan and price IDs.
//
// Its lists are never null, so an embedded page can loop over them unchecked.
type CostDashboardProjection struct {
	CustomerID          string                      `json:"customer_id"`
	TenantID            string                      `json:"tenant_id"`
	BillingPeriod       CostDashboardPeriod         `json:"billing_period"`
	Subscriptions       []CostDashboardSubscription `json:"subscriptions"`
	Usage               []CostDashboardMeter        `json:"usage"`
	Totals              []CostDashboardTotal        `json:"totals"`
	ProjectedTotalCents int64                       `json:"projected_total_cents"`
	// Credits has one entry for each currency, ordered by currency.
	Credits []CostDashboardCredits `json:"credits"`
	// Livemode is false for test data. The page then shows a "Test mode"
	// banner.
	Livemode bool `json:"livemode"`
	// Purchase is what the customer can buy with POST .../topups. It is null
	// when any purchase would be refused, or when that could not be read.
	Purchase *CostDashboardPurchase `json:"purchase"`
}

// CostDashboardPurchase is the credit a customer can buy: in Currency,
// MinAmountCents or more (customer_topup_min_cents).
type CostDashboardPurchase struct {
	Currency       string `json:"currency"`
	MinAmountCents int64  `json:"min_amount_cents"`
}

// CostDashboardCredits is the customer's credit in one currency. Amounts in
// two currencies are never added.
//
// BalanceCents moves when an invoice draws the credit, not as usage arrives.
// EstimatedRemainingCents is the live figure: the balance less
// WaitingForCreditCents and UnbilledUsageCents, never below zero.
// PastZeroCents is how far below it would be. So estimated − past zero =
// balance − waiting − unbilled.
type CostDashboardCredits struct {
	Currency                  string `json:"currency"`
	BalanceCents              int64  `json:"balance_cents"`
	CommitRemainingCents      int64  `json:"commit_remaining_cents"`
	PromotionalRemainingCents int64  `json:"promotional_remaining_cents"`
	WaitingForCreditCents     int64  `json:"waiting_for_credit_cents"`
	UnbilledUsageCents        int64  `json:"unbilled_usage_cents"`
	EstimatedRemainingCents   int64  `json:"estimated_remaining_cents"`
	PastZeroCents             int64  `json:"past_zero_cents"`
}

type CostDashboardPeriod struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Source string    `json:"source"` // "subscription" | "no_subscription"
}

type CostDashboardSubscription struct {
	ID                 string    `json:"id"`
	PlanName           string    `json:"plan_name"`
	Currency           string    `json:"currency"`
	CurrentPeriodStart time.Time `json:"current_period_start"`
	CurrentPeriodEnd   time.Time `json:"current_period_end"`
}

type CostDashboardMeter struct {
	EventName        string               `json:"event_name"`
	MeterName        string               `json:"meter_name"`
	Unit             string               `json:"unit"`
	Currency         string               `json:"currency"`
	TotalQuantity    string               `json:"total_quantity"`
	TotalAmountCents int64                `json:"total_amount_cents"`
	Prices           []CostDashboardPrice `json:"prices"`
}

// CostDashboardPrice is the usage one price billed this period. A price that
// takes every event has no dimension_match.
type CostDashboardPrice struct {
	DimensionMatch    map[string]string `json:"dimension_match,omitempty"`
	Quantity          string            `json:"quantity"`
	AmountCents       int64             `json:"amount_cents"`
	UnitAmountDecimal *string           `json:"unit_amount_decimal,omitempty"`
}

type CostDashboardTotal struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// mergeCredits joins the two credit reads by currency: the commit and
// promotional amounts from summary, the live figures from live. The result is
// ordered by currency and never nil.
func mergeCredits(summary []CostDashboardCredits, live domain.CreditLiveBalance) []CostDashboardCredits {
	byCurrency := map[string]*CostDashboardCredits{}
	entry := func(c string) *CostDashboardCredits {
		if byCurrency[c] == nil {
			byCurrency[c] = &CostDashboardCredits{Currency: c}
		}
		return byCurrency[c]
	}
	for _, s := range summary {
		e := entry(s.Currency)
		e.CommitRemainingCents = s.CommitRemainingCents
		e.PromotionalRemainingCents = s.PromotionalRemainingCents
		e.BalanceCents = s.BalanceCents
	}
	for _, l := range live.Balances {
		e := entry(l.Currency)
		e.BalanceCents = l.BalanceCents
		e.WaitingForCreditCents = l.WaitingForCreditCents
		e.UnbilledUsageCents = l.UnbilledUsageCents
		e.EstimatedRemainingCents = l.EstimatedRemainingCents
		e.PastZeroCents = l.PastZeroCents
	}
	out := make([]CostDashboardCredits, 0, len(byCurrency))
	for _, e := range byCurrency {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

// GetByToken returns the cost page of the customer the token belongs to. It
// returns errs.ErrNotFound for an unknown token; the handler answers 401.
//
// A customer with no active subscription gets their credit, empty lists and
// billing_period.source "no_subscription", so the page can still show the
// balance.
func (a *CostDashboardAssembler) GetByToken(ctx context.Context, token string) (any, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}

	cust, err := a.customers.GetByCostDashboardToken(ctx, token)
	if err != nil {
		return nil, err
	}

	// Read in the customer's own mode, live or test. The public route sets
	// none, and reads would default to live and find nothing for a test
	// customer.
	ctx = postgres.WithLivemode(ctx, cust.Livemode)
	// The usage and the live credit below sum the same events. The memo makes
	// that one read.
	ctx, _ = WithAggregationMemo(ctx)

	_, found, err := a.subscriptions.ActiveByCustomer(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read the active subscription: %w", err)
	}
	// Fail when the credit cannot be read: a zero balance would be wrong for
	// a customer who holds credit.
	summary, err := a.credits.CreditSummary(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read credits: %w", err)
	}
	if a.live == nil {
		return nil, fmt.Errorf("read live credit balance: reader not wired")
	}
	live, err := a.live.LiveCreditBalance(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read live credit balance: %w", err)
	}
	credits := mergeCredits(summary, live)

	if a.purchases == nil {
		return nil, fmt.Errorf("read the purchase offer: reader not wired")
	}
	// Offer nothing to an archived customer, whose purchase would be refused
	// (customer.startPurchase). Offer nothing when the read fails either: the
	// rest of the page does not depend on it, and the purchase checks again.
	var purchase *CostDashboardPurchase
	if cust.Status != domain.CustomerStatusArchived {
		if purchase, err = a.purchases.PurchaseOffer(ctx, cust.TenantID, cust.ID); err != nil {
			slog.WarnContext(ctx, "cost link: could not read what the customer can buy, so it offers nothing",
				"tenant_id", cust.TenantID, "customer_id", cust.ID, "error", err)
			purchase = nil
		}
	}

	if !found {
		return CostDashboardProjection{
			Credits:       credits,
			CustomerID:    cust.ID,
			TenantID:      cust.TenantID,
			BillingPeriod: CostDashboardPeriod{Source: "no_subscription"},
			Subscriptions: []CostDashboardSubscription{},
			Usage:         []CostDashboardMeter{},
			Totals:        []CostDashboardTotal{},
			Livemode:      cust.Livemode,
			Purchase:      purchase,
		}, nil
	}

	res, err := a.usageService.Get(ctx, cust.TenantID, cust.ID, CustomerUsagePeriod{})
	if err != nil {
		return nil, fmt.Errorf("compose usage: %w", err)
	}

	proj := CostDashboardProjection{
		CustomerID: cust.ID,
		TenantID:   cust.TenantID,
		Livemode:   cust.Livemode,
		Purchase:   purchase,
		BillingPeriod: CostDashboardPeriod{
			Start:  res.Period.From,
			End:    res.Period.To,
			Source: "subscription",
		},
		Subscriptions: make([]CostDashboardSubscription, 0, len(res.Subscriptions)),
		Usage:         make([]CostDashboardMeter, 0, len(res.Meters)),
		Totals:        make([]CostDashboardTotal, 0, len(res.Totals)),
	}

	for _, s := range res.Subscriptions {
		proj.Subscriptions = append(proj.Subscriptions, CostDashboardSubscription{
			ID:                 s.ID,
			PlanName:           s.PlanName,
			Currency:           s.Currency,
			CurrentPeriodStart: s.CurrentPeriodStart,
			CurrentPeriodEnd:   s.CurrentPeriodEnd,
		})
	}

	for _, m := range res.Meters {
		prices := make([]CostDashboardPrice, 0, len(m.Prices))
		for _, p := range m.Prices {
			if p.NoPrice {
				// Leave out usage no price bills. It is for the seller to
				// fix, not for the customer to see.
				continue
			}
			prices = append(prices, CostDashboardPrice{
				DimensionMatch:    p.DimensionMatch,
				Quantity:          p.Quantity.String(),
				AmountCents:       p.AmountCents,
				UnitAmountDecimal: p.UnitAmountDecimal,
			})
		}
		proj.Usage = append(proj.Usage, CostDashboardMeter{
			EventName:        m.EventName,
			MeterName:        m.MeterName,
			Unit:             m.Unit,
			Currency:         m.Currency,
			TotalQuantity:    m.TotalQuantity.String(),
			TotalAmountCents: m.TotalAmountCents,
			Prices:           prices,
		})
	}

	for _, t := range res.Totals {
		proj.Totals = append(proj.Totals, CostDashboardTotal(t))
		var err error
		if proj.ProjectedTotalCents, err = domain.SumCents(proj.ProjectedTotalCents, t.AmountCents); err != nil {
			return CostDashboardProjection{}, fmt.Errorf("cost dashboard projected total: %w", err)
		}
	}
	proj.Credits = credits

	return proj, nil
}
