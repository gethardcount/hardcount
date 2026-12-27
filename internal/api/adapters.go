package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/paymentmethods"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/gethardcount/hardcount/internal/user"
)

// compositePaymentSetupStore implements payment.PaymentSetupStore on the
// canonical sources: customers.stripe_customer_id and payment_methods. A
// read builds the CustomerPaymentSetup shape from the canonical state. A
// write keeps only stripe_customer_id, the one part the new design owns, and
// drops the rest. Card details reach paymentmethods.Service through the
// webhook attach path.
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
	// Find the default active payment method. List returns only active rows
	// (detached_at IS NULL), with the is_default row first.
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

// PaymentReadyCustomers answers GetPaymentSetup's readiness question for many
// customers in two reads, instead of two per customer (#1142). Ready means an
// active default payment method (GetPaymentSetup's PaymentSetupReady) and a
// Stripe customer to charge. The invoice attention classifier asks for this
// pair.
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

// UpsertPaymentSetupAudited runs the audit emission (ADR-090) on the
// transaction of the mapping write, the only lasting change on this path.
func (a *compositePaymentSetupStore) UpsertPaymentSetupAudited(ctx context.Context, tenantID string, ps domain.CustomerPaymentSetup, emit func(tx *sql.Tx) error) (domain.CustomerPaymentSetup, error) {
	// Only the stripe_customer_id mapping is written on this path. Card
	// details, the default flag and setup_status live on payment_methods,
	// which paymentmethods.Service writes from the webhook attach path. The
	// other fields on ps are ignored. Each one either repeats
	// payment_methods, or is left over from the state machine of the
	// dropped summary table.
	if ps.StripeCustomerID != "" && ps.CustomerID != "" {
		if err := a.customers.SetStripeCustomerIDAudited(ctx, tenantID, ps.CustomerID, ps.StripeCustomerID, emit); err != nil {
			return domain.CustomerPaymentSetup{}, err
		}
	}
	// When no mapping write happened (an id is missing), the emission is
	// dropped on purpose: there is no lasting change to attach evidence to.
	// Return the composed view after the write, so callers see their write.
	return a.GetPaymentSetup(ctx, tenantID, ps.CustomerID)
}

// stripeCustomerResolverAdapter implements payment.CustomerByStripeIDResolver
// over the customer store. It lets the setup_intent.succeeded webhook map a
// SetupIntent's `customer` (a Stripe customer ID) back to the Hardcount
// customer, without payment/ importing customer/. Like the other adapters
// here, it lives in the composition root: the package that wires the domains
// together.
type stripeCustomerResolverAdapter struct {
	customers *customer.PostgresStore
}

func (a *stripeCustomerResolverAdapter) CustomerIDByStripeID(ctx context.Context, tenantID, stripeCustomerID string) (string, error) {
	c, err := a.customers.GetByStripeCustomerID(ctx, tenantID, stripeCustomerID)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// paymentReadinessAdapter implements billing.PaymentReadiness. It combines
// customer.PostgresStore, for the Stripe customer ID, with
// paymentmethods.Service, for the canonical "is there a default active
// payment method?" query. Each fact has one source:
//   - customers.stripe_customer_id maps the customer to its Stripe customer
//     (one to one, created when first needed).
//   - payment_methods is the canonical store of a customer's payment
//     methods. The default row (is_default=true, detached_at IS NULL) is
//     the one to charge. List filters out detached rows in its query.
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
			// Return the default card's Stripe PaymentMethod id, so the
			// engine charges this card and not Stripe's own default.
			// List filters out detached rows, so this one is never
			// detached and can always be charged.
			return cust.StripeCustomerID, pm.StripePaymentMethodID, nil
		}
	}
	// A Stripe customer with no default payment method, for example one
	// created in Stripe whose card was removed. The engine reads the empty id
	// as "no payment method ready", and queues a retry for when one is
	// attached.
	return cust.StripeCustomerID, "", nil
}

// invoiceWriterAdapter adapts invoice.PostgresStore to billing.InvoiceWriter.
// The embedded store supplies every method whose name already matches the
// engine's. The methods below exist only because the engine names them
// differently.
type invoiceWriterAdapter struct {
	*invoice.PostgresStore
}

func (a *invoiceWriterAdapter) GetInvoice(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	return a.Get(ctx, tenantID, id)
}

func (a *invoiceWriterAdapter) CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	return a.CreateWithLineItemsTx(ctx, tx, tenantID, inv, items)
}

// unbilledUsageAdapter implements creditnote.UnbilledUsageReader over the
// billing engine's live credit figure: the usage no invoice has billed yet,
// per currency, which an unused credit refund counts as credit already used.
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

// creditNoteListerAdapter implements invoice.CreditNoteLister over
// creditnote.Service.
type creditNoteListerAdapter struct {
	svc *creditnote.Service
}

func (a *creditNoteListerAdapter) List(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return a.svc.List(ctx, creditnote.ListFilter{
		TenantID:  tenantID,
		InvoiceID: invoiceID,
		// Request the store's maximum. An unset Limit falls back to the
		// store default (50) without saying so. The timeline handler
		// reports `truncated` when the response comes back at the cap.
		Limit: invoice.CreditNoteLaneCap,
	})
}

// ListIssued is every issued credit note on the invoice, unpaged, for the
// invoice PDF (dashboard download, email and hosted page).
func (a *creditNoteListerAdapter) ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return a.svc.ListIssuedForInvoice(ctx, tenantID, invoiceID)
}

// invoiceAuditStampsAdapter implements invoice.AuditStampFetcher over
// audit.Logger.Query. The timeline uses it for the wall-clock stamp it adds
// to lifecycle rows when they are read (ADR-104), and for who did it on
// lifecycle, credit-note and resolve rows (ADR-128). It is narrow on
// purpose: one resource's entries, capped. An invoice's, a credit note's or
// a payment-recovery run's audit trail is dozens of rows at most, and the
// join reads only the transition actions.
type invoiceAuditStampsAdapter struct {
	logger *audit.Logger
}

func (a *invoiceAuditStampsAdapter) ListByResource(ctx context.Context, tenantID, resourceType, resourceID string) ([]domain.AuditEntry, error) {
	// 100 is Query's hard cap: it clamps a larger limit, so asking for more
	// would be a silent fallback. Rows come newest first. A resource with
	// more than 100 audit rows would lose its oldest entries, which are the
	// transition stamps the join wants. Such a row then shows bare rather
	// than wrong. This is accepted: 100 audit rows on one invoice means
	// about 90 operator sends or exports. If a real invoice ever gets there,
	// revisit this with a query filtered by Action.
	entries, _, err := a.logger.Query(ctx, tenantID, audit.QueryFilter{
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Limit:        100,
	})
	return entries, err
}

// invoiceSubscriptionLabelAdapter implements invoice.SubscriptionLabeler over
// subscription.PostgresStore. It returns the name an invoice's activity rows
// show on their link to its subscription (ADR-128 rule 8).
type invoiceSubscriptionLabelAdapter struct {
	store *subscription.PostgresStore
}

func (a *invoiceSubscriptionLabelAdapter) SubscriptionLabel(ctx context.Context, tenantID, subscriptionID string) (string, error) {
	sub, err := a.store.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return "", err
	}
	if sub.DisplayName != "" {
		return sub.DisplayName, nil
	}
	return sub.Code, nil
}

// customerEmailFetcherAdapter adapts customer.PostgresStore to
// payment.CustomerEmailResolver.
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
	// customers.email is the one canonical recipient. The billing profile's
	// legal_name still wins for display, because the operator types the
	// document's display name there. The send target is always cust.Email.
	if bp, err := a.store.GetBillingProfile(ctx, tenantID, customerID); err == nil {
		if bp.LegalName != "" {
			name = bp.LegalName
		}
	}
	// AdditionalEmails come from the same row read, with no extra query.
	// They are CC'd on the billing-state emails (receipt, payment failed),
	// as the ADR-082 coverage matrix sets out.
	return email, name, cust.AdditionalEmails, nil
}

// passwordResetEmailAdapter adapts email.OutboxSender, or the direct
// *email.Sender, to the narrower 2-arg signature of user.EmailSender. The
// user package sends password-reset emails before the operator signs in, so
// it has no tenant or display-name context. Empty values flow through to
// email.Sender.brandingFor, which falls back to the platform defaults.
// Production wires the outbox-backed sender, so reset emails are durable.
type passwordResetEmailAdapter struct {
	sender interface {
		SendPasswordReset(ctx context.Context, tenantID, to, displayName, resetURL string) error
	}
}

func (a *passwordResetEmailAdapter) SendPasswordReset(ctx context.Context, tenantID, email, resetLink string) error {
	// The email address is also the display name, so the body says "Hi
	// alice@example.com" rather than "Hi Alice". That is accepted, in
	// exchange for not passing the user's display_name through the
	// password-reset request flow. tenantID comes from
	// user.Service.IssueResetToken, so the outbox row carries the right
	// tenant for operators to see.
	return a.sender.SendPasswordReset(ctx, tenantID, email, email, resetLink)
}

// invoiceEmailEventsAdapter implements invoice.EmailEventLister over
// email.OutboxStore.ListByInvoice. The invoice timeline uses it to show the
// customer's notification emails beside the payment rows.
// It only converts shapes, because the query already keeps only the email
// types that concern an invoice.
type invoiceEmailEventsAdapter struct {
	store *email.OutboxStore
}

func (a *invoiceEmailEventsAdapter) ListByInvoice(ctx context.Context, tenantID, invoiceID, invoiceNumber string) ([]invoice.EmailEventRow, error) {
	rows, err := a.store.ListByInvoice(ctx, tenantID, invoiceID, invoiceNumber)
	if err != nil {
		return nil, err
	}
	out := make([]invoice.EmailEventRow, 0, len(rows))
	for _, r := range rows {
		to, _ := r.Payload["to"].(string)
		trigger, _ := r.Payload["trigger"].(string)
		cnNumber, _ := r.Payload["credit_note_number"].(string)
		out = append(out, invoice.EmailEventRow{
			ID:               r.ID,
			EmailType:        r.EmailType,
			Status:           r.Status,
			To:               to,
			Trigger:          trigger,
			EffectiveAt:      r.EffectiveAt,
			SendFailure:      emailSendFailure(r.Status, r.LastError),
			SkipReason:       r.SkipReason,
			CreditNoteNumber: cnNumber,
		})
	}
	return out, nil
}

// emailSendFailure maps a failed outbox row's stored error to a send failure
// that the activity line names in plain words (activity.SendFailure*). The
// stored error is the dispatcher's hErr.Error(), which keeps each sentinel's
// own message. So matching a sentinel's text is an exact key into this
// package's own errors. Any other error has no plain-words name, and stays in
// the server's records.
//
// suppressedBefore00275 is the text of the error that refused a bounced or
// complained address until migration 00275 removed bounce tracking; rows
// failed with it before the upgrade keep their line.
const suppressedBefore00275 = "email: recipient suppressed (bounced or complained)"

func emailSendFailure(status, lastError string) string {
	if status != "failed" || lastError == "" {
		return ""
	}
	switch {
	case strings.Contains(lastError, email.ErrSMTPNotConfigured.Error()):
		return activity.SendFailureSMTPNotConfigured
	case strings.Contains(lastError, suppressedBefore00275):
		return activity.SendFailureRecipientSuppressed
	case strings.Contains(lastError, email.ErrInvalidRecipient.Error()):
		return activity.SendFailureInvalidRecipient
	}
	return ""
}

// customerSentEmailsAdapter implements customer.SentEmailsLister over
// email.OutboxStore.ListByCustomer. It converts shapes, reads fields from the
// payload (recipient, invoice and credit-note numbers, trigger), and applies
// the send-failure mapping the invoice timeline uses. So the customer package
// does not import the email package, and both cards word an email from the
// same facts.
type customerSentEmailsAdapter struct {
	store *email.OutboxStore
}

func (a *customerSentEmailsAdapter) ListByCustomer(ctx context.Context, tenantID, customerID string) ([]customer.SentEmailOutboxRow, error) {
	rows, err := a.store.ListByCustomer(ctx, tenantID, customerID)
	if err != nil {
		return nil, err
	}
	out := make([]customer.SentEmailOutboxRow, 0, len(rows))
	for _, r := range rows {
		to, _ := r.Payload["to"].(string)
		invNum, _ := r.Payload["invoice_number"].(string)
		cnNumber, _ := r.Payload["credit_note_number"].(string)
		trigger, _ := r.Payload["trigger"].(string)
		out = append(out, customer.SentEmailOutboxRow{
			ID:               r.ID,
			EmailType:        r.EmailType,
			Recipient:        to,
			Status:           r.Status,
			LastError:        r.LastError,
			CreatedAt:        r.CreatedAt,
			DispatchedAt:     r.DispatchedAt,
			InvoiceNumber:    invNum,
			InvoiceID:        r.InvoiceID,
			CreditNoteNumber: cnNumber,
			CreditNoteID:     r.CreditNoteID,
			Trigger:          trigger,
			SendFailure:      emailSendFailure(r.Status, r.LastError),
			SkipReason:       r.SkipReason,
			EffectiveAt:      r.EffectiveAt,
		})
	}
	return out, nil
}

// pmCustomerLookupAdapter implements paymentmethods.CustomerLookup over
// customer.PostgresStore. paymentmethods does not import customer, which
// keeps the dependency graph one-way. wire.go wires this adapter, so the
// operator's send-setup-email endpoint can read the recipient address and
// display name from the canonical customer row.
type pmCustomerLookupAdapter struct {
	store *customer.PostgresStore
}

func (a *pmCustomerLookupAdapter) GetForSetupLink(ctx context.Context, tenantID, customerID string) (email, displayName string, err error) {
	c, err := a.store.Get(ctx, tenantID, customerID)
	if err != nil {
		return "", "", err
	}
	return c.Email, c.DisplayName, nil
}

// subscriptionCheckerAdapter implements customer.SubscriptionChecker over the
// subscription store, for the billing-profile currency guard (ADR-100).
type subscriptionCheckerAdapter struct {
	subs subscriptionReader
}

// subscriptionReader is the subscription read the currency guard needs, on
// the guard's transaction. Satisfied by *subscription.PostgresStore.
type subscriptionReader interface {
	CustomerPlanCurrencyTx(ctx context.Context, tx *sql.Tx, customerID string) (subscription.SubPlanCurrency, error)
}

// planEnderAdapter ends a customer's plan for the customer archive, over
// subscription.Service, and gives the customer package its own error for a
// plan that changed while its end was priced.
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

// PlanCurrency is the currency pin's own query (ADR-100 G3): the plan
// currency of the customer's active subscription, read on the guard's
// transaction.
func (a *subscriptionCheckerAdapter) PlanCurrency(ctx context.Context, tx *sql.Tx, customerID string) (customer.SubscriptionCurrency, error) {
	p, err := a.subs.CustomerPlanCurrencyTx(ctx, tx, customerID)
	return customer.SubscriptionCurrency{Code: p.SubCode, Currency: p.Currency}, err
}

// memberUserDirectoryAdapter implements dashmembers.UserDirectory over the
// user package: the store for lookups and for the account and membership
// writes on the accept's transaction, and user.HashPassword for the password
// rules. It keeps dashmembers decoupled from internal/user.
type memberUserDirectoryAdapter struct {
	*user.PostgresStore
}

func (memberUserDirectoryAdapter) HashPassword(plaintext string) (string, error) {
	return user.HashPassword(plaintext)
}

// memberTenantNamerAdapter resolves the workspace display name for
// invite emails and the accept page.
type memberTenantNamerAdapter struct {
	svc *tenant.Service
}

func (a *memberTenantNamerAdapter) GetTenantName(ctx context.Context, tenantID string) (string, error) {
	t, err := a.svc.Get(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return t.Name, nil
}

// customerTopupStarter adapts the invoice service to customer.TopupStarter:
// it starts the customer's purchase and returns the address of the top-up's
// payment page. StartCustomerTopup refuses when pageBaseURL is empty
// (SetHostedPayConfigured), so the address is never a bare path.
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

// costDashboardPurchases adapts the invoice service to the cost link's
// purchase block (usage.CostDashboardPurchases).
type costDashboardPurchases struct{ invoices *invoice.Service }

func (a costDashboardPurchases) PurchaseOffer(ctx context.Context, tenantID, customerID string) (*usage.CostDashboardPurchase, error) {
	offer, err := a.invoices.CustomerTopupOfferFor(ctx, tenantID, customerID)
	if err != nil || offer == nil {
		return nil, err
	}
	return &usage.CostDashboardPurchase{Currency: offer.Currency, MinAmountCents: offer.MinCents}, nil
}

// costDashboardCredits adapts the credit service to the narrow reader the
// public cost-dashboard assembler uses (usage.CostDashboardCreditReader), so
// the usage package does not import the credit domain.
type costDashboardCredits struct{ svc *credit.Service }

// CreditSummary returns, per currency (ADR-129), the customer's ledger
// balance and what is left of their prepaid commit and promotional credit.
// Both reads run on a tenant-scoped transaction in the mode already pinned on
// ctx.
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

// usageOpenPeriods implements usage.OpenPeriodReader. Usage ingest reads
// it, before the write, to answer an event with its billing_status (ADR-120,
// ADR-130): the open period with its plan's prices. The rule itself lives in
// usage (usage.OpenPeriodOf), and this type only reads.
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

// OpenPeriod reads the customer's active subscription, its window in the
// current period (billing.WindowOf, the one the close uses), and its plan's
// prices from the plan's pin of the period (billing.PinOf; ADR-130 §4, with
// the from_now versions inside the window). The prices record whether the
// pin had passed when read.
// nil: no active subscription with a current period.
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
		// No billing interval: the close refuses to bill it, and no window
		// holds an event.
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
	// A pin passed when it is before the read's clock, to the microsecond a
	// timestamptz holds.
	prices := usage.PriceSet{Ahead: !pin.At.Truncate(time.Microsecond).Before(read.ReadAt), ByMeter: matchesAt(pp, pin.At)}
	for _, v := range pp.FromNow {
		if n := len(prices.Changes); n == 0 || !prices.Changes[n-1].From.Equal(v.ValidFrom) {
			prices.Changes = append(prices.Changes, usage.PricesFrom{From: v.ValidFrom, ByMeter: matchesAt(pp, v.ValidFrom)})
		}
	}
	// The close began to bill the subscription where its coverage starts;
	// an empty coverage never billed.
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

// customerCurrencyFactsAdapter is invoice.CustomerCurrencyFacts: the stored
// facts a manual invoice's currency must agree with (ADR-100, ADR-129), as
// plain strings so the invoice package imports neither domain.
type customerCurrencyFactsAdapter struct {
	profiles interface {
		GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
	}
	subs interface {
		CustomerPlanCurrency(ctx context.Context, tenantID, customerID string) (subscription.SubPlanCurrency, error)
	}
}

// CustomerCurrencyFacts returns the billing profile's currency ("" when there
// is no profile) and the currency of the customer's plan ("" when they have
// none). A read error is returned.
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
