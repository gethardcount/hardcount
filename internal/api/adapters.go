package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/paymentmethods"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/usage"
)

// compositePaymentSetupStore implements payment.PaymentSetupStore. It reads a
// customer's card setup from customers and payment_methods. It writes only the
// Stripe customer ID, because cards are saved by paymentmethods.Service.
type compositePaymentSetupStore struct {
	customers *customer.PostgresStore
	pms       *paymentmethods.Service
}

func (a *compositePaymentSetupStore) GetPaymentSetup(ctx context.Context, tenantID, customerID string) (domain.CustomerPaymentSetup, error) {
	cust, err := a.customers.Get(ctx, tenantID, customerID)
	if err != nil {
		return domain.CustomerPaymentSetup{}, err
	}
	pms, err := a.pms.List(ctx, tenantID, customerID)
	if err != nil {
		return domain.CustomerPaymentSetup{}, err
	}
	ps := domain.CustomerPaymentSetup{
		CustomerID:       customerID,
		TenantID:         tenantID,
		StripeCustomerID: cust.StripeCustomerID,
		UpdatedAt:        cust.UpdatedAt,
		CreatedAt:        cust.CreatedAt,
	}
	// List returns only payment methods that are still attached, the default
	// one first.
	for _, pm := range pms {
		if pm.IsDefault {
			ps.SetupStatus = domain.PaymentSetupReady
			ps.DefaultPaymentMethodPresent = true
			ps.PaymentMethodType = pm.Type
			ps.StripePaymentMethodID = pm.StripePaymentMethodID
			ps.CardBrand = pm.CardBrand
			ps.CardLast4 = pm.CardLast4
			ps.CardExpMonth = pm.CardExpMonth
			ps.CardExpYear = pm.CardExpYear
			return ps, nil
		}
	}
	// A Stripe customer with no default payment method yet is pending. No
	// Stripe customer at all is missing.
	if cust.StripeCustomerID != "" {
		ps.SetupStatus = domain.PaymentSetupPending
	} else {
		ps.SetupStatus = domain.PaymentSetupMissing
	}
	return ps, nil
}

// PaymentReadyCustomers reports for many customers whether they can be
// charged: they have a Stripe customer and a default payment method. It needs
// two reads in all, not two for each customer.
func (a *compositePaymentSetupStore) PaymentReadyCustomers(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(customerIDs))
	if len(customerIDs) == 0 {
		return out, nil
	}
	custs, err := a.customers.GetMany(ctx, tenantID, customerIDs)
	if err != nil {
		return nil, err
	}
	withDefault, err := a.pms.CustomersWithDefault(ctx, tenantID, customerIDs)
	if err != nil {
		return nil, err
	}
	for _, c := range custs {
		if withDefault[c.ID] && c.StripeCustomerID != "" {
			out[c.ID] = true
		}
	}
	return out, nil
}

// UpsertPaymentSetupAudited saves the customer's Stripe ID and runs emit,
// which writes the audit row, in the same transaction (ADR-090).
func (a *compositePaymentSetupStore) UpsertPaymentSetupAudited(ctx context.Context, tenantID string, ps domain.CustomerPaymentSetup, emit func(tx *sql.Tx) error) (domain.CustomerPaymentSetup, error) {
	// Only the Stripe customer ID is saved here. The other fields of ps are
	// ignored, because they are kept in payment_methods.
	if ps.StripeCustomerID != "" && ps.CustomerID != "" {
		if err := a.customers.SetStripeCustomerIDAudited(ctx, tenantID, ps.CustomerID, ps.StripeCustomerID, emit); err != nil {
			return domain.CustomerPaymentSetup{}, err
		}
	}
	// Without an ID nothing was saved, and emit did not run. Read the setup
	// again, so that the caller sees what was saved.
	return a.GetPaymentSetup(ctx, tenantID, ps.CustomerID)
}

// paymentReadinessAdapter implements billing.PaymentReadiness. The Stripe
// customer ID comes from customers, and the card to charge is the default one
// in payment_methods.
type paymentReadinessAdapter struct {
	customers *customer.PostgresStore
	pms       *paymentmethods.Service
}

func (a *paymentReadinessAdapter) ResolveForCharge(ctx context.Context, tenantID, customerID string) (string, string, error) {
	cust, err := a.customers.Get(ctx, tenantID, customerID)
	if err != nil {
		return "", "", err
	}
	if cust.StripeCustomerID == "" {
		// No Stripe customer yet, so nothing to charge automatically.
		return "", "", nil
	}
	pms, err := a.pms.List(ctx, tenantID, customerID)
	if err != nil {
		return "", "", err
	}
	for _, pm := range pms {
		if pm.IsDefault {
			// Name the card to charge. Otherwise Stripe would choose its own
			// default. List returns only cards that are still attached.
			return cust.StripeCustomerID, pm.StripePaymentMethodID, nil
		}
	}
	// A Stripe customer with no default payment method, for example one
	// created in Stripe whose card was removed. The engine reads the empty id
	// as "no payment method ready", and queues a retry for when one is
	// attached.
	return cust.StripeCustomerID, "", nil
}

// unbilledUsageAdapter implements creditnote.UnbilledUsageReader with the
// billing engine: the usage that no invoice has billed yet, by currency. A
// refund of unused credit counts it as used.
type unbilledUsageAdapter struct{ engine *billing.Engine }

func (a unbilledUsageAdapter) UnbilledUsage(ctx context.Context, tenantID, customerID string) (map[string]int64, error) {
	live, err := a.engine.LiveCreditBalance(ctx, tenantID, customerID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(live.Balances))
	for _, b := range live.Balances {
		out[b.Currency] = b.UnbilledUsageCents
	}
	return out, nil
}

// creditNoteListerAdapter implements invoice.CreditNoteLister.
type creditNoteListerAdapter struct {
	svc *creditnote.Service
}

func (a *creditNoteListerAdapter) List(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return a.svc.List(ctx, creditnote.ListFilter{
		TenantID:  tenantID,
		InvoiceID: invoiceID,
		// Ask for the most that the store returns. Without a limit it would
		// return only 50. The timeline says so when there are more.
		Limit: invoice.CreditNoteLaneCap,
	})
}

// ListIssued returns every issued credit note of an invoice, for its PDF.
func (a *creditNoteListerAdapter) ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return a.svc.ListIssuedForInvoice(ctx, tenantID, invoiceID)
}

// invoiceAuditStampsAdapter implements invoice.AuditStampFetcher. An invoice's
// timeline reads from the audit log when each step happened in real time
// (ADR-104), and who did it (ADR-128).
type invoiceAuditStampsAdapter struct {
	logger *audit.Logger
}

func (a *invoiceAuditStampsAdapter) ListByResource(ctx context.Context, tenantID, resourceType, resourceID string) ([]domain.AuditEntry, error) {
	// Read the 100 newest rows. An invoice with more, which would take about
	// 90 emails or exports, shows its oldest steps without this detail.
	entries, _, err := a.logger.Query(ctx, tenantID, audit.QueryFilter{
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Limit:        100,
	})
	return entries, err
}

// invoiceSubscriptionLabelAdapter implements invoice.SubscriptionLabeler. It
// returns the name that an invoice's timeline shows for its subscription
// (ADR-128).
type invoiceSubscriptionLabelAdapter struct {
	store *subscription.PostgresStore
}

func (a *invoiceSubscriptionLabelAdapter) SubscriptionLabel(ctx context.Context, tenantID, subscriptionID string) (string, error) {
	sub, err := a.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return "", err
	}
	return sub.DisplayName, nil
}

// customerEmailFetcherAdapter implements payment.CustomerEmailResolver.
type customerEmailFetcherAdapter struct {
	store *customer.PostgresStore
}

func (a *customerEmailFetcherAdapter) GetCustomerEmail(ctx context.Context, tenantID, customerID string) (string, string, []string, error) {
	cust, err := a.store.Get(ctx, tenantID, customerID)
	if err != nil {
		return "", "", nil, err
	}
	email := cust.Email
	name := cust.DisplayName
	// The email always goes to the customer's own address. The name comes from
	// the billing profile if it has a legal name.
	if bp, err := a.store.GetBillingProfile(ctx, tenantID, customerID); err == nil {
		if bp.LegalName != "" {
			name = bp.LegalName
		}
	}
	// AdditionalEmails get a copy of receipts and payment-failed emails
	// (ADR-082).
	return email, name, cust.AdditionalEmails, nil
}

// subscriptionCheckerAdapter implements customer.SubscriptionChecker
// (ADR-100).
type subscriptionCheckerAdapter struct {
	subs subscriptionReader
}

// subscriptionReader reads the currency of a customer's plan.
// *subscription.PostgresStore implements it.
type subscriptionReader interface {
	CustomerPlanCurrencyTx(ctx context.Context, tx *sql.Tx, customerID string) (subscription.SubPlanCurrency, error)
}

// planEnderAdapter implements customer.PlanEnder. It turns the subscription
// package's error for a plan that changed meanwhile into
// customer.ErrPlanChanged.
type planEnderAdapter struct{ subs *subscription.Service }

func (a planEnderAdapter) PrepareEndPlan(ctx context.Context, tenantID, customerID string) (func(tx *sql.Tx) error, func(), error) {
	end, afterCommit, err := a.subs.PrepareEndPlan(ctx, tenantID, customerID)
	if err != nil {
		return nil, nil, planChangedAsCustomer(err)
	}
	return func(tx *sql.Tx) error { return planChangedAsCustomer(end(tx)) }, afterCommit, nil
}

func planChangedAsCustomer(err error) error {
	if errors.Is(err, subscription.ErrPeriodMoved) {
		return customer.ErrPlanChanged
	}
	return err
}

// PlanCurrency implements customer.SubscriptionChecker.
func (a *subscriptionCheckerAdapter) PlanCurrency(ctx context.Context, tx *sql.Tx, customerID string) (customer.SubscriptionCurrency, error) {
	p, err := a.subs.CustomerPlanCurrencyTx(ctx, tx, customerID)
	return customer.SubscriptionCurrency{PlanName: p.PlanName, Currency: p.Currency}, err
}

// customerTopupStarter implements customer.TopupStarter. StartCustomerTopup
// refuses when pageBaseURL is empty (SetHostedPayConfigured), so the address
// is never only a path.
type customerTopupStarter struct {
	invoices    *invoice.Service
	pageBaseURL string
}

func (a customerTopupStarter) StartCustomerTopup(ctx context.Context, tenantID, customerID string, amountCents int64) (string, error) {
	inv, err := a.invoices.StartCustomerTopup(ctx, tenantID, customerID, amountCents)
	if err != nil {
		return "", err
	}
	return weblink.Build(a.pageBaseURL, nil, "invoice", inv.PublicToken)
}

// costDashboardPurchases implements usage.CostDashboardPurchases: what the
// customer can buy from their cost page.
type costDashboardPurchases struct{ invoices *invoice.Service }

func (a costDashboardPurchases) PurchaseOffer(ctx context.Context, tenantID, customerID string) (*usage.CostDashboardPurchase, error) {
	offer, err := a.invoices.CustomerTopupOfferFor(ctx, tenantID, customerID)
	if err != nil || offer == nil {
		return nil, err
	}
	return &usage.CostDashboardPurchase{Currency: offer.Currency, MinAmountCents: offer.MinCents}, nil
}

// costDashboardCredits implements usage.CostDashboardCreditReader.
type costDashboardCredits struct{ svc *credit.Service }

// CreditSummary returns for each currency the customer's balance, and what is
// left of the credit they paid for and of their promotional credit (ADR-129).
func (a costDashboardCredits) CreditSummary(ctx context.Context, tenantID, customerID string) ([]usage.CostDashboardCredits, error) {
	balances, err := a.svc.GetBalance(ctx, tenantID, customerID)
	if err != nil {
		return nil, fmt.Errorf("credit balance: %w", err)
	}
	grants, err := a.svc.ListGrants(ctx, tenantID, customerID, false)
	if err != nil {
		return nil, fmt.Errorf("credit grants: %w", err)
	}
	remaining := map[string]credit.CurrencyRemaining{}
	for _, r := range grants.RemainingByCurrency {
		remaining[r.Currency] = r
	}
	out := make([]usage.CostDashboardCredits, 0, len(balances))
	for _, b := range balances {
		out = append(out, usage.CostDashboardCredits{
			Currency:                  b.Currency,
			BalanceCents:              b.BalanceCents,
			CommitRemainingCents:      remaining[b.Currency].CommitRemainingCents,
			PromotionalRemainingCents: remaining[b.Currency].PromotionalRemainingCents,
		})
	}
	return out, nil
}

// usageOpenPeriods implements usage.OpenPeriodReader. Before usage is saved,
// it reads the open period and the plan's prices. From them comes the
// billing_status in the answer (ADR-120, ADR-130). The rule is in
// usage.OpenPeriodOf.
type usageOpenPeriods struct {
	subs    usageLiveSubscriptions
	pricing usagePriceReader
}

type usageLiveSubscriptions interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (domain.Subscription, bool, error)
	Coverage(ctx context.Context, tenantID, subscriptionID string) (domain.Coverage, bool, error)
}

type usagePriceReader interface {
	PricesFromPins(ctx context.Context, tenantID string, pins []pricing.PlanPin) (pricing.PinsRead, error)
}

// OpenPeriod returns the customer's current period (billing.WindowOf) and the
// plan's prices for it, or nil without an active subscription. The prices are
// those at the period's price date (billing.PinOf), with the later versions
// that apply from their own date (ADR-130). They also say whether that date
// has passed.
func (a usageOpenPeriods) OpenPeriod(ctx context.Context, tenantID, customerID string) (*usage.OpenPeriod, error) {
	sub, found, err := a.subs.ActiveByCustomer(ctx, tenantID, customerID)
	if err != nil {
		return nil, fmt.Errorf("read the active subscription: %w", err)
	}
	if !found || sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return nil, nil
	}
	start, end := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
	cov, ok, err := a.subs.Coverage(ctx, tenantID, sub.ID)
	if err != nil {
		return nil, fmt.Errorf("billing intervals of %s: %w", sub.ID, err)
	}
	if !ok {
		// Without a billing interval the period is never billed, so no event
		// is in it.
		p, _ := usage.OpenPeriodOf(sub, start, start, usage.PriceSet{}, nil)
		return &p, nil
	}
	w := billing.WindowOf(sub, cov, start, end)
	pin := billing.PinOf(sub, start, w)
	read, err := a.pricing.PricesFromPins(ctx, tenantID, []pricing.PlanPin{{PlanID: sub.PlanID, At: pin.At, Until: pin.Until}})
	if err != nil {
		return nil, fmt.Errorf("prices of the plan: %w", err)
	}
	pp := read.Prices[0]
	// Compare in microseconds, which is what the database keeps.
	prices := usage.PriceSet{Ahead: !pin.At.Truncate(time.Microsecond).Before(read.ReadAt), ByMeter: matchesAt(pp, pin.At)}
	for _, v := range pp.FromNow {
		if n := len(prices.Changes); n == 0 || !prices.Changes[n-1].From.Equal(v.ValidFrom) {
			prices.Changes = append(prices.Changes, usage.PricesFrom{From: v.ValidFrom, ByMeter: matchesAt(pp, v.ValidFrom)})
		}
	}
	// Billing starts where the coverage does. An empty coverage was never
	// billed.
	var billedFrom *time.Time
	if cov.End == nil || cov.End.After(cov.Start) {
		billedFrom = &cov.Start
	}
	p, ok := usage.OpenPeriodOf(sub, w.From, w.To, prices, billedFrom)
	if !ok {
		return nil, nil
	}
	return &p, nil
}

// matchesAt returns, by meter, the dimension_match of each price of pp in
// force at at (domain.PricesFromPin.PricesAt). A meter with none is left
// out.
func matchesAt(pp domain.PricesFromPin, at time.Time) map[string][]map[string]string {
	out := map[string][]map[string]string{}
	for _, m := range pp.Meters() {
		for _, p := range pp.PricesAt(m, at) {
			out[m] = append(out[m], p.DimensionMatch)
		}
	}
	return out
}

// customerCurrencyFactsAdapter implements invoice.CustomerCurrencyFacts: the
// currencies that a manual invoice must agree with (ADR-100, ADR-129).
type customerCurrencyFactsAdapter struct {
	profiles interface {
		GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
	}
	subs interface {
		CustomerPlanCurrency(ctx context.Context, tenantID, customerID string) (subscription.SubPlanCurrency, error)
	}
}

// CustomerCurrencyFacts returns the currency of the billing profile and that
// of the customer's plan, each "" when there is none.
func (a customerCurrencyFactsAdapter) CustomerCurrencyFacts(ctx context.Context, tenantID, customerID string) (string, string, error) {
	profile := ""
	bp, err := a.profiles.GetBillingProfile(ctx, tenantID, customerID)
	switch {
	case err == nil:
		profile = bp.Currency
	case !errors.Is(err, errs.ErrNotFound):
		return "", "", fmt.Errorf("read billing profile: %w", err)
	}
	plan, err := a.subs.CustomerPlanCurrency(ctx, tenantID, customerID)
	if err != nil {
		return "", "", fmt.Errorf("read the plan's currency: %w", err)
	}
	return profile, plan.Currency, nil
}
