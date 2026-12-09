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

// CostDashboardAssembler builds the sanitized projection served by
// GET /v1/public/cost-dashboard/{token}. Two responsibilities:
//   - resolve the public token to a customer (via the customer store)
//   - compose the usage view (via CustomerUsageService) and sanitize
//     it into the public envelope
//
// Lives in the usage package because the heavy lifting is the usage
// math; the customer-package handler imports it via the narrow
// CostDashboardService interface (returns `any` to keep the customer
// package free of usage-domain types).
type CostDashboardAssembler struct {
	customers     CustomerTokenLookup
	usageService  *CustomerUsageService
	subscriptions SubscriptionLister
	credits       CostDashboardCreditReader
	live          CostDashboardLiveBalance
	purchases     CostDashboardPurchases
}

// CostDashboardPurchases says what the customer can buy from their cost link,
// or nil when they can buy nothing. Implemented in internal/api over
// invoice.Service.CustomerTopupOfferFor, the checks the purchase itself makes.
type CostDashboardPurchases interface {
	PurchaseOffer(ctx context.Context, tenantID, customerID string) (*CostDashboardPurchase, error)
}

// SetPurchases wires the purchase block. A setter because the invoice service
// is built after this assembler at boot.
func (a *CostDashboardAssembler) SetPurchases(p CostDashboardPurchases) { a.purchases = p }

// CostDashboardLiveBalance computes the customer's live credit figure. It is
// the same function the secret-key read GET /v1/credits/balance/{id}/live
// serves (billing.Engine.LiveCreditBalance), so the public page and the API
// never show different numbers for one customer.
type CostDashboardLiveBalance interface {
	LiveCreditBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error)
}

// SetLiveBalanceReader wires the live credit figure. A setter because the
// billing engine is built after this assembler at boot.
func (a *CostDashboardAssembler) SetLiveBalanceReader(r CostDashboardLiveBalance) { a.live = r }

// CostDashboardCreditReader is the narrow surface the assembler uses to read
// a customer's credit position. The credit service implements it through an
// adapter in internal/api, so this package does not import the credit domain.
// CreditSummary returns one entry per currency the customer holds credit in
// (ADR-129), with Currency, BalanceCents and the commit/promotional split
// set.
type CostDashboardCreditReader interface {
	CreditSummary(ctx context.Context, tenantID, customerID string) ([]CostDashboardCredits, error)
}

// CustomerTokenLookup is the narrow surface the assembler uses to
// resolve the cost-dashboard token to a customer. RLS-bypass
// implementation lives in customer.PostgresStore.GetByCostDashboardToken
// (the token IS the credential — no tenant context yet).
type CustomerTokenLookup interface {
	GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error)
}

// NewCostDashboardAssembler wires the public-projection assembler.
// All four deps are required, and so are SetLiveBalanceReader and
// SetPurchases before serving.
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

// CostDashboardProjection is the wire shape returned from
// GET /v1/public/cost-dashboard/{token}. Slice fields default to non-
// nil so the wire emits "[]" not "null" — embed widgets iterate
// without null guards.
//
// What's deliberately ABSENT (sanitization contract):
//   - email, display_name, external_id, metadata (customer PII)
//   - billing_profile (legal name, address, tax_id)
//   - warnings (operator-facing tech messages from CustomerUsageService)
//   - plan_id and price_id (internal identifiers; plan_name is enough for
//     display)
//
// What's PRESENT:
//   - customer_id + tenant_id (caller already has the token, so these
//     are not secrets)
//   - billing_period { start, end, source }
//   - subscriptions (id + plan_name + currency + period only)
//   - usage[] (meter + per-price breakdown, by the events each price takes)
//   - totals[] (per-currency rollup)
//   - projected_total_cents (sum across currencies — Stripe-style
//     single-number summary the widget surfaces as the headline)
//   - credits (balance, remaining prepaid commit and promotional credit,
//     usage not yet billed, and an estimate of what is left after it)
//   - purchase (what the customer can buy from the link, or null)
type CostDashboardProjection struct {
	CustomerID          string                      `json:"customer_id"`
	TenantID            string                      `json:"tenant_id"`
	BillingPeriod       CostDashboardPeriod         `json:"billing_period"`
	Subscriptions       []CostDashboardSubscription `json:"subscriptions"`
	Usage               []CostDashboardMeter        `json:"usage"`
	Totals              []CostDashboardTotal        `json:"totals"`
	ProjectedTotalCents int64                       `json:"projected_total_cents"`
	// Credits is the credit position, one entry per currency (ADR-129),
	// ordered by currency.
	Credits []CostDashboardCredits `json:"credits"`
	// Livemode marks whether this dashboard reflects real-money usage; the
	// embed shows a "Test mode" banner when false. Shipped in the JSON
	// contract pre-outreach so partner UIs never face a mid-pilot schema
	// addition (ADR-032 consumer-ready JSON).
	Livemode bool `json:"livemode"`
	// Purchase is what the customer can buy with POST .../topups: null when a
	// purchase is refused whatever the amount, for a reason known before the
	// tax provider is asked (CostDashboardPurchases), or when that could not
	// be read.
	Purchase *CostDashboardPurchase `json:"purchase"`
}

// CostDashboardPurchase is the credit a customer can buy from their cost
// link: in Currency, from MinAmountCents (customer_topup_min_cents).
type CostDashboardPurchase struct {
	Currency       string `json:"currency"`
	MinAmountCents int64  `json:"min_amount_cents"`
}

// CostDashboardCredits is the customer's credit position in one currency
// (issue #86, ADR-129). Amounts in two currencies are never added together.
//
// BalanceCents is the ledger balance: it moves when an invoice draws the
// credit, not as usage arrives. EstimatedRemainingCents is the figure a "live
// balance" widget wants: the balance less WaitingForCreditCents and
// UnbilledUsageCents, never below zero, with PastZeroCents beside it.
//
// UnbilledUsageCents is NOT projected_total_cents: the projection sums
// every currency, and unbilled usage is one currency's. The five live
// fields come from CostDashboardLiveBalance (issue #1019), so the block adds
// up on its own: estimated - past zero = balance - waiting - unbilled.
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

// CostDashboardPrice is the usage one price took this period. A catch-all
// price has no dimension_match.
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

// mergeCredits joins the ledger summary and the live figure by currency: the
// five live fields come from the live read, the commit/promotional split from
// the summary. The result is ordered by
// currency and is never nil.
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

// GetByToken resolves the token, composes the usage view, sanitizes,
// and returns the public projection. Returns errs.ErrNotFound when
// the token doesn't match a customer — the handler surfaces this as
// 401 (anti-enumeration).
//
// Empty-state contract: when the customer has no active subscription
// (no_subscription branch), the response carries empty subscriptions,
// usage and totals, the customer's credits, and
// `billing_period.source = "no_subscription"` instead of a 5xx, so the
// embed widget can render a clean empty state that still shows the balance.
func (a *CostDashboardAssembler) GetByToken(ctx context.Context, token string) (any, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}

	cust, err := a.customers.GetByCostDashboardToken(ctx, token)
	if err != nil {
		return nil, err
	}

	// Pin the resolved customer's mode onto ctx before any TxTenant read.
	// The public cost-dashboard route arrives with no mode set, so the
	// downstream RLS livemode predicate would default to live — and every
	// read for a test-mode customer would return nothing (500 in prod).
	// The token lookup runs under TxBypass and is the only place we learn
	// the customer's mode, so we propagate it here.
	ctx = postgres.WithLivemode(ctx, cust.Livemode)
	// The usage view and the live credit figure below aggregate the same
	// meters over the same period; the memo makes that one scan, not two.
	ctx, _ = WithAggregationMemo(ctx)

	// Empty-state short-circuit. Without an active sub the usage path
	// requires an explicit window; we don't have one here so we return
	// the empty-state envelope directly.
	_, found, err := a.subscriptions.ActiveByCustomer(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read the active subscription: %w", err)
	}
	// A failed credit read fails the response. Showing a zero balance to a
	// customer who holds credit would be wrong and silent.
	summary, err := a.credits.CreditSummary(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read credits: %w", err)
	}
	// Same rule for the live figure: an estimate we could not compute is an
	// error, never a guess.
	if a.live == nil {
		return nil, fmt.Errorf("read live credit balance: reader not wired")
	}
	live, err := a.live.LiveCreditBalance(ctx, cust.TenantID, cust.ID)
	if err != nil {
		return nil, fmt.Errorf("read live credit balance: %w", err)
	}
	// One read supplies the five live figures of each currency, so each
	// entry is consistent with itself.
	credits := mergeCredits(summary, live)

	if a.purchases == nil {
		return nil, fmt.Errorf("read the purchase offer: reader not wired")
	}
	// An archived customer's purchase is refused (customer.startPurchase), so
	// nothing is offered. A failed read offers nothing either, and is logged:
	// the purchase itself checks again, and the rest of the answer, which
	// partners embed, does not depend on it.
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
				// Usage no price took is operator information (a pricing
				// gap); the customer-facing projection shows only billed
				// usage.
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
