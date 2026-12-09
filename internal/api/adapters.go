package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/paymentmethods"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/gethardcount/hardcount/internal/user"
)

// compositePaymentSetupStore implements payment.PaymentSetupStore on the
// canonical sources: customers.stripe_customer_id and payment_methods. It
// lets payment/stripe.go keep its PaymentSetupStore wiring while the
// deprecated customer_payment_setups table is read-only on its way out. A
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

func (a *compositePaymentSetupStore) UpsertPaymentSetup(ctx context.Context, tenantID string, ps domain.CustomerPaymentSetup) (domain.CustomerPaymentSetup, error) {
	return a.UpsertPaymentSetupAudited(ctx, tenantID, ps, nil)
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
// engine's. The four below exist only because the engine names them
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

// creditGrantAdapter implements creditnote.CreditGranter over credit.Service.
type creditGrantAdapter struct {
	svc *credit.Service
}

// LockTopupGrantAndBalanceTx and RetireForTopupNoteTx (below) pass
// a note on a top-up to credit.Service, on the credit note's transaction: the
// note reads the grant and the customer's balance, then takes back the credit
// it paid for (ADR-080).
func (a *creditGrantAdapter) LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	g, spendable, found, err := a.svc.LockTopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(g), spendable, found, err
}

func (a *creditGrantAdapter) TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	g, spendable, found, err := a.svc.TopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(g), spendable, found, err
}

func (a *creditGrantAdapter) RetireForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, creditNoteID, creditNoteNumber string, slice, refundedGrossCents, grossPaidCents int64, lostDispute bool) (int64, error) {
	res, err := a.svc.RetireForTopupNoteTx(ctx, tx, tenantID, invoiceID, creditNoteID, creditNoteNumber, slice, refundedGrossCents, grossPaidCents, lostDispute)
	if err != nil {
		return 0, err
	}
	return res.RemainingAfterCents, nil
}

// unbilledUsageAdapter implements creditnote.UnbilledUsageReader over the
// billing engine's live credit figure: the usage no invoice has billed yet,
// per currency, which commit relief counts as credit already used.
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

// stripeCustomerEnsurer finds or creates the Stripe customer for a Hardcount
// customer, and saves the mapping. *paymentmethods.StripeAdapter satisfies
// it. It is a one-method interface here, so api/adapters.go does not need to
// import paymentmethods directly.
type stripeCustomerEnsurer interface {
	EnsureStripeCustomer(ctx context.Context, tenantID, customerID string) (string, error)
}

// hostedInvoiceStripeAdapter implements hostedinvoice.CheckoutSessionCreator
// over *payment.StripeClients. The caller is a public, unauthenticated
// request. Livemode comes from the request ctx, where
// hostedinvoice.resolveInvoice pinned it from the GetByPublicToken row. The
// adapter picks the matching Stripe key and builds a Checkout Session in
// payment mode, with one line item that holds the whole total. Hardcount
// computes the tax, so Stripe's automatic_tax is off on purpose: the
// UnitAmount already includes the tax from the invoice row.
//
// The metadata sets hardcount_purpose=hosted_invoice_pay. The payment-intent
// webhook path then routes a successful charge to Invoice.RecordPayment by
// its invoice_id, instead of taking it for a subscription-billing charge.
//
// `ensurer` finds or creates the Stripe customer, so the Checkout session
// can attach the saved card to it. Without `customer` and
// `setup_future_usage=off_session`, Stripe takes the card but never links it
// to the Hardcount customer's Stripe customer record. The "save card" tick
// on the hosted page would then do nothing.
type hostedInvoiceStripeAdapter struct {
	clients *payment.StripeClients
	ensurer stripeCustomerEnsurer
	// sessions is the checkout-claim ledger (ADR-068). The claim is written
	// first, and the Stripe idempotency key comes from the claim, so one
	// invoice can never hold two live sessions that take payment.
	sessions *payment.CheckoutSessionStore
	// audit emits inside the transaction (ADR-090), so the hosted-checkout
	// claim, the flow's one lasting change, carries its evidence atomically.
	// It is set at construction: a public money path reached with a
	// customer's token must never run unaudited without a word.
	audit *audit.Logger
	// belowMinimum records Stripe refusing the session as below its minimum
	// charge, as a charge's refusal is recorded (payment.Stripe). For a
	// customer with no card, the Pay click is the only place Hardcount
	// learns it.
	belowMinimum checkoutBelowMinimumRecorder
}

// checkoutBelowMinimumRecorder is the one method of payment.Stripe the hosted
// Pay flow needs.
type checkoutBelowMinimumRecorder interface {
	RecordCheckoutBelowMinimum(ctx context.Context, tenantID string, inv domain.Invoice, bm *payment.BelowMinimumError)
}

func (a *hostedInvoiceStripeAdapter) CreateInvoicePaymentSession(
	ctx context.Context, tenantID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	if a == nil || a.clients == nil {
		return "", fmt.Errorf("stripe not configured")
	}
	if a.sessions == nil {
		// Fail loudly. Creating a session without the claim ledger allows
		// the double charge this adapter exists to prevent (ADR-068).
		return "", fmt.Errorf("hosted invoice: checkout session store not wired")
	}
	// Livemode comes from ctx, where resolveInvoice pinned it from the
	// public_token lookup. Do not read it with a raw db.Pool query on
	// `invoices`: that table has RLS, and without app.tenant_id or
	// app.bypass_rls on the session the policy returns no rows ("resolve
	// livemode: sql: no rows in result set").
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	sc, err := a.clients.Resolve(ctx, tenantID, livemode)
	if err != nil {
		return "", fmt.Errorf("read Stripe credentials for livemode=%v: %w", livemode, err)
	}
	if sc == nil {
		return "", errs.StripeNotConnected()
	}
	if a.ensurer == nil {
		return "", fmt.Errorf("hosted invoice: Stripe customer ensurer not wired")
	}
	stripeCustomerID, err := a.ensurer.EnsureStripeCustomer(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return "", fmt.Errorf("ensure stripe customer: %w", err)
	}

	// ---- Claim protocol (ADR-068) ----
	// Reuse an open claim when its session is still live and its amount
	// still matches. Supersede it when it has expired or the amount changed.
	// When two POSTs race, the loser gets the winner's session through the
	// claim's idempotency key. To re-drive a claim is to send its Stripe
	// create again with that key.
	claim, err := a.sessions.GetOpenForInvoice(ctx, tenantID, inv.ID)
	switch {
	case err == nil:
		expired := claim.ExpiresAt != nil && time.Now().After(claim.ExpiresAt.Add(-time.Minute))
		if claim.URL == "" && time.Since(claim.CreatedAt) > checkoutPendingRedriveLimit {
			// A pending claim too old to re-drive: supersede and claim fresh.
			expired = true
		}
		drifted := claim.AmountCents != inv.AmountDueCents
		if !expired && !drifted && claim.URL != "" {
			// Plain reuse: both devices get the same session. Nothing
			// changes, because the claim already exists and only its
			// winner emitted a row. Tell the audit observer so. Otherwise
			// a customer who clicks "Pay" twice is reported as an
			// uncovered change forever. A detector that raises false
			// alarms on a normal retry is one nobody keeps (ADR-090).
			audit.MarkSkip(ctx)
			return claim.URL, nil
		}
		if !expired && !drifted && claim.URL == "" {
			// A pending claim: a crash between insert and create, or a
			// racing winner still creating. Re-drive the create with the
			// claim's own idempotency key, and Stripe returns the same
			// session either way. There is no new claim row, so there is
			// no emission: declare the skip, as above.
			audit.MarkSkip(ctx)
			return a.mintForClaim(ctx, sc, claim, stripeCustomerID, inv, successURL, cancelURL)
		}
		if (drifted || expired) && claim.StripeSessionID != "" {
			// The amount changed, or the claim is at the end of its life,
			// and its session may still be live: the customer may be
			// paying it right now. Ask Stripe for the session's real state
			// before creating a second way to pay. Expiring a completed
			// session fails, and creating a new one anyway would charge
			// twice.
			if perr := a.expireStripeSession(ctx, sc, claim.StripeSessionID); perr != nil {
				if errors.Is(perr, payment.ErrSessionCompleted) {
					// The customer already paid the old amount. The
					// webhook settles it and escalates the amount
					// mismatch. Never create a new session here.
					return "", payment.ErrChargeInFlight
				}
				// Neither expired nor confirmed closed: the old page may
				// still take payment, so a second page could take two
				// payments. Fail, and the customer retries. The old page
				// also expires on its own within the hour.
				return "", fmt.Errorf("expire the previous payment page: %w", perr)
			}
		}
		// Supersede with a compare-and-set, so exactly one concurrent
		// caller wins the right to create the new session.
		if won, sErr := a.sessions.Supersede(ctx, tenantID, claim.ID); sErr != nil {
			return "", fmt.Errorf("supersede stale claim: %w", sErr)
		} else if !won {
			// Another caller superseded and is creating the session. Fall
			// through to ClaimOpen, which returns that caller's new claim
			// (the loser protocol).
			_ = won
		}
	case errors.Is(err, errs.ErrNotFound):
		// No open claim. Claim fresh below, after closing any session that
		// a credit apply superseded. A credit apply changes the row in its
		// own transaction and never reaches Stripe. So the old session can
		// still take payment, and a new one beside it would leave the
		// customer two live pages.
		if cerr := a.expireSupersededSessions(ctx, sc, tenantID, inv.ID); cerr != nil {
			return "", cerr
		}
	default:
		return "", fmt.Errorf("read open checkout claim: %w", err)
	}

	var emit func(tx *sql.Tx, claim payment.CheckoutClaim) error
	if a.audit != nil {
		emit = func(tx *sql.Tx, claim payment.CheckoutClaim) error {
			return a.audit.LogInTx(ctx, tx, audit.Entry{
				Action:        domain.AuditActionUpdate,
				ResourceType:  "invoice",
				ResourceID:    inv.ID,
				ResourceLabel: inv.InvoiceNumber,
				Metadata: map[string]any{
					"action":       "hosted_checkout_started",
					"amount_cents": claim.AmountCents,
					"currency":     claim.Currency,
					"claim_id":     claim.ID,
				},
			})
		}
	}
	freshClaim, _, err := a.sessions.ClaimOpenAudited(ctx, tenantID, inv.ID, inv.AmountDueCents, inv.Currency, livemode, emit)
	if err != nil {
		// ErrInvoiceNotPayable and ErrChargeInFlight return typed, and the
		// handler maps them to accurate 409s.
		return "", err
	}
	if freshClaim.URL != "" {
		// Loser protocol fast path: the winner already filled the session.
		return freshClaim.URL, nil
	}
	return a.mintForClaim(ctx, sc, freshClaim, stripeCustomerID, inv, successURL, cancelURL)
}

// hostedInvoiceCheckoutParams builds the Stripe Checkout session request for
// one hosted-invoice claim. It is a pure function of its inputs: every
// re-drive replays the claim id as the idempotency key, and Stripe rejects a
// replayed key whose params changed.
func hostedInvoiceCheckoutParams(
	claim payment.CheckoutClaim, stripeCustomerID string, inv domain.Invoice, successURL, cancelURL string,
) *stripe.CheckoutSessionCreateParams {
	currency := strings.ToLower(claim.Currency)
	productName := "Invoice " + inv.InvoiceNumber
	if inv.BillingReason == domain.BillingReasonTopup {
		// A top-up has no number until it is paid. Stripe's page shows one
		// line for the whole amount, so its name says the tax in it.
		productName = "Prepaid credit"
		if inv.TaxAmountCents > 0 {
			taxName := inv.TaxName
			if taxName == "" {
				taxName = "tax"
			}
			productName += ": " + domain.FormatMoneyMinor(inv.AmountDueCents-inv.TaxAmountCents, inv.Currency) +
				" plus " + domain.FormatMoneyMinor(inv.TaxAmountCents, inv.Currency) + " " + taxName
		}
	}
	// Put the metadata on both the session and the PaymentIntent. Session
	// metadata lives only on the checkout_session object, and Stripe does
	// not copy it to the PaymentIntent. The webhook path routes
	// payment_intent.succeeded to Invoice.MarkPaid by reading
	// hardcount_invoice_id from the PaymentIntent's metadata
	// (payment/handler.go line 195). So PaymentIntentData.Metadata is the
	// copy that matters. The session copy lets an operator see it when
	// looking at a checkout session in the Stripe dashboard.
	meta := map[string]string{
		"hardcount_invoice_id":  inv.ID,
		"hardcount_tenant_id":   claim.TenantID,
		"hardcount_customer_id": inv.CustomerID,
		"hardcount_purpose":     payment.PurposeHostedInvoicePay,
	}
	// `customer` with `setup_future_usage=off_session` is Stripe's standard
	// pattern for "charge now, and save the card to charge future invoices
	// automatically" (https://docs.stripe.com/payments/save-during-payment).
	// Without `customer`, Stripe makes a guest checkout, and the
	// PaymentMethod is never attached to anything. Without
	// `setup_future_usage`, the one-time PaymentIntent uses up the card and
	// detaches it. The next automatic charge needs both.
	return &stripe.CheckoutSessionCreateParams{
		Customer: stripe.String(stripeCustomerID),
		Mode:     stripe.String(string(stripe.CheckoutSessionModePayment)),
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{
			{
				Quantity: stripe.Int64(1),
				PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
					Currency:   stripe.String(currency),
					UnitAmount: stripe.Int64(claim.AmountCents),
					ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
						Name: stripe.String(productName),
					},
				},
			},
		},
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		WalletOptions: &stripe.CheckoutSessionCreateWalletOptionsParams{
			Link: &stripe.CheckoutSessionCreateWalletOptionsLinkParams{Display: stripe.String(domain.CheckoutLinkDisplay)},
		},
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		PaymentIntentData: &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			Metadata:         meta,
			Description:      stripe.String(productName),
			SetupFutureUsage: stripe.String("off_session"),
		},
		// Expire the session at Stripe after 1h (Stripe allows 30m at
		// least, and defaults to 24h). With only the database TTL, a session
		// could take payment for about 23h with no one seeing it (ADR-068).
		// The expiry counts from the claim's creation, not from this call.
		// Every re-drive reuses the claim id as the idempotency key, and
		// Stripe rejects a replayed key whose params changed. So an expiry
		// counted from the call would break every retry.
		ExpiresAt: stripe.Int64(checkoutSessionExpiry(claim).Unix()),
		// Charge in the invoice's own currency. Unset, Stripe applies the
		// account's Adaptive Pricing setting, and may preselect the buyer's
		// local currency with a 2-4% conversion fee. The bank statement
		// then no longer matches the invoice and receipt (for example,
		// USD 10.29 charged as INR 1,010.68).
		AdaptivePricing: &stripe.CheckoutSessionCreateAdaptivePricingParams{
			Enabled: stripe.Bool(false),
		},
		Params: stripe.Params{
			Metadata: meta,
			// The claim id, so every re-drive for this claim gets the
			// same Stripe session.
			IdempotencyKey: stripe.String(claim.ID),
		},
	}
}

// mintForClaim creates the Stripe Checkout session for one claim, or
// re-drives it idempotently, and fills the claim row. The idempotency key is
// the claim id. So a crash before the fill, a concurrent loser and a retry
// all get the same session from Stripe, and one invoice can never have two
// live sessions that take payment.
func (a *hostedInvoiceStripeAdapter) mintForClaim(
	ctx context.Context, sc *stripe.Client, claim payment.CheckoutClaim,
	stripeCustomerID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	sess, err := sc.V1CheckoutSessions.Create(ctx, hostedInvoiceCheckoutParams(claim, stripeCustomerID, inv, successURL, cancelURL))
	if err != nil {
		// A definite refusal made no session, so nothing can be paid on
		// this claim: release it. Left open, an unfilled claim reads as a
		// link about to reach the customer. It then holds every charge on
		// the invoice for 65 minutes
		// (domain.HostedCheckoutLiveSQL). An unclear answer keeps the claim,
		// because its re-drive replays the same idempotency key.
		if payment.IsDefiniteRefusal(err) {
			if rerr := a.sessions.ReleaseRefused(ctx, claim.TenantID, claim.ID); rerr != nil {
				slog.WarnContext(ctx, "checkout: releasing a claim Stripe refused failed; it stops holding charges 65 minutes after it was made",
					"claim_id", claim.ID, "invoice_id", claim.InvoiceID, "error", rerr)
			}
		}
		// Below the minimum, the customer cannot pay this amount online at
		// all, and the page says so (409 amount_below_minimum). Record it
		// the way a charge's refusal is recorded. The invoice is stamped, so
		// the page drops its Pay button and the operator sees the notice.
		// Unrecorded, a card-less invoice would keep its Pay button.
		if bm := payment.BelowMinimumOf(err); bm != nil {
			if a.belowMinimum == nil {
				slog.ErrorContext(ctx, "checkout: Stripe refused the session as below its minimum, and no recorder is wired to record it",
					"invoice_id", inv.ID)
			} else {
				a.belowMinimum.RecordCheckoutBelowMinimum(ctx, claim.TenantID, inv, bm)
			}
			return "", bm
		}
		return "", fmt.Errorf("checkout session: %w", err)
	}
	// Save Stripe's actual expiry, which Stripe may clamp, with a
	// compare-and-set. Losing the compare-and-set to a concurrent re-drive is
	// fine: same session, same values.
	expiresAt := time.Unix(sess.ExpiresAt, 0).UTC()
	status, fErr := a.sessions.FillSession(ctx, claim.TenantID, claim.ID, sess.ID, sess.URL, expiresAt)
	if fErr != nil {
		// Never hand out a session Hardcount has not recorded. The
		// reconciler and the expire sweeps find sessions by their recorded
		// id, so an unrecorded one could be paid with nothing ever looking
		// at it. The customer retries, and the re-drive replays the same
		// session and fills the row.
		return "", fmt.Errorf("record checkout session: %w", fErr)
	}
	if status != "open" {
		// The claim was replaced while this create was in flight, by a
		// credit apply, a settle or the pending-claim supersede. A newer
		// claim owns the invoice, so handing out this URL would leave two
		// live pages. Close this session. If this expire fails, the
		// recorded id lets the sweeps finish the job.
		if perr := a.expireStripeSession(ctx, sc, sess.ID); perr != nil {
			slog.WarnContext(ctx, "checkout: expire of a replaced claim's session failed",
				"claim_id", claim.ID, "error", perr)
		}
		return "", payment.ErrChargeInFlight
	}
	return sess.URL, nil
}

// checkoutSessionTTL is how long a hosted Checkout session stays payable at
// Stripe. domain.HostedCheckoutLiveSQL writes this window as SQL literals
// (an unfilled claim blocks charges for 1h + 5m), so a change here must
// change those too.
const checkoutSessionTTL = time.Hour

// checkoutPendingRedriveLimit bounds how long a claim whose Stripe create
// never landed may be re-driven. Stripe requires expires_at at least 30
// minutes ahead, and the expiry is fixed when the claim is created. So past
// this age, a create that never reached Stripe can no longer succeed. Such a
// claim's URL was never handed out, because mintForClaim returns a URL only
// once it is recorded. So superseding the claim leaves nothing payable
// behind.
const checkoutPendingRedriveLimit = 25 * time.Minute

func checkoutSessionExpiry(claim payment.CheckoutClaim) time.Time {
	return claim.CreatedAt.Add(checkoutSessionTTL)
}

// expireSupersededSessions expires, at Stripe, every superseded session of
// the invoice that may still be live. A completed one means the customer
// already paid it. It then returns ErrChargeInFlight, so no new session is
// created, and the webhook or the reconciler settles the payment. A session
// that can be neither expired nor confirmed closed fails the create, because
// two payable pages for one invoice could take two payments.
func (a *hostedInvoiceStripeAdapter) expireSupersededSessions(ctx context.Context, sc *stripe.Client, tenantID, invoiceID string) error {
	live, err := a.sessions.ListUnresolvedForInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return fmt.Errorf("list superseded checkout sessions: %w", err)
	}
	for _, c := range live {
		if c.Status != "superseded" {
			continue
		}
		perr := a.expireStripeSession(ctx, sc, c.StripeSessionID)
		switch {
		case perr == nil:
			if mErr := a.sessions.MarkExpired(ctx, tenantID, c.ID); mErr != nil {
				slog.WarnContext(ctx, "checkout: record superseded session expiry failed",
					"invoice_id", invoiceID, "claim_id", c.ID, "error", mErr)
			}
		case errors.Is(perr, payment.ErrSessionCompleted):
			return payment.ErrChargeInFlight
		default:
			// Unknown state: the superseded page may still take payment,
			// so do not create another one beside it. Fail, and the
			// customer retries.
			return fmt.Errorf("expire superseded payment page %s: %w", c.StripeSessionID, perr)
		}
	}
	return nil
}

// expireStripeSession tries to expire a live session, and classifies a
// failure. A completed session returns payment.ErrSessionCompleted, and the
// caller must not create a new one. An already expired session counts as
// success.
func (a *hostedInvoiceStripeAdapter) expireStripeSession(ctx context.Context, sc *stripe.Client, sessionID string) error {
	_, err := sc.V1CheckoutSessions.Expire(ctx, sessionID, &stripe.CheckoutSessionExpireParams{})
	if err == nil {
		return nil
	}
	// Classify by the session's live status. The text of the expire error is
	// not a contract.
	sess, rErr := sc.V1CheckoutSessions.Retrieve(ctx, sessionID, &stripe.CheckoutSessionRetrieveParams{})
	if rErr != nil {
		return err // original failure: state unknown, callers do not mint
	}
	switch sess.Status {
	case stripe.CheckoutSessionStatusComplete:
		return payment.ErrSessionCompleted
	case stripe.CheckoutSessionStatusExpired:
		return nil // already expired = the outcome we wanted
	}
	return err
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

// usageOpenPeriods implements usage.OpenPeriodReader. Usage ingest and the
// held-usage release read it, before the write, to answer an event with its
// billing_status (ADR-120, ADR-130): the open period with its plans' prices.
// The rule itself lives in usage (usage.OpenPeriodOf), and this type only
// reads.
type usageOpenPeriods struct {
	subs    usageLiveSubscriptions
	pricing usagePriceReader
}

type usageLiveSubscriptions interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (domain.Subscription, bool, error)
	ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error)
	ListCustomerEndedCoverage(ctx context.Context, tenantID, customerID, excludeSubID string, from, to time.Time) ([]domain.SubscriptionIntervals, error)
}

type usagePriceReader interface {
	PricesFromPins(ctx context.Context, tenantID string, pins []pricing.PlanPin) (pricing.PinsRead, error)
}

// OpenPeriod reads the customer's active subscription and, for its current
// period:
//   - how the close bills the period (billing.PeriodPlans): the plan
//     stretches, from its billing intervals, and each plan's pin, the
//     instant its prices are read for the period;
//   - where the customer's earlier subscriptions left a plan in the period,
//     and the pin each read that plan's prices at (billing.CoverageEnds).
//
// Then, in one read, it reads each plan's prices from its pin of the period
// (ADR-130 §4, with the from_now versions inside its stretches), and each
// ended plan's prices up to where it ended. Each set of the period's prices
// records whether its pin had passed when read. From the meters the plans
// price in the period, and where the ended plans stopped billing each meter
// (billing.CoverageEnd.MeterEnds), it builds the period's usage windows, the
// same ones the close uses (billing.PeriodPlan.UsageWindows).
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
	intervals, err := a.subs.ListPlanIntervals(ctx, tenantID, sub.ID)
	if err != nil {
		return nil, fmt.Errorf("billing intervals of %s: %w", sub.ID, err)
	}
	period := billing.PeriodPlans(sub, start, end, intervals)
	others, err := a.subs.ListCustomerEndedCoverage(ctx, tenantID, sub.CustomerID, sub.ID, start, end)
	if err != nil {
		return nil, fmt.Errorf("other subscriptions' coverage of %s: %w", sub.ID, err)
	}
	ended := billing.CoverageEnds(others, start, end)
	planIDs := slices.Sorted(maps.Keys(period.Pins))
	pins := make([]pricing.PlanPin, len(planIDs), len(planIDs)+len(ended))
	for i, planID := range planIDs {
		pins[i] = pricing.PlanPin{PlanID: planID, At: period.Pins[planID].At, Until: period.Pins[planID].Until}
	}
	for _, c := range ended {
		pins = append(pins, pricing.PlanPin{PlanID: c.PlanID, At: c.Pin, Until: c.EndsAt})
	}
	read, err := a.pricing.PricesFromPins(ctx, tenantID, pins)
	if err != nil {
		return nil, fmt.Errorf("prices of the plans: %w", err)
	}
	// PricesFromPins answers in pin order: the period's plans, then the ended
	// plans.
	var coverage []domain.MeterCoverageEnd
	for i, c := range ended {
		coverage = append(coverage, c.MeterEnds(read.Prices[len(planIDs)+i])...)
	}
	plans := map[string]usage.PriceSet{}
	planMeters := map[string][]string{}
	for i, planID := range planIDs {
		pp := read.Prices[i]
		// A pin passed when it is before the read's clock, to the
		// microsecond a timestamptz holds.
		ps := usage.PriceSet{Ahead: !pins[i].At.Truncate(time.Microsecond).Before(read.ReadAt), ByMeter: matchesAt(pp, pins[i].At)}
		for _, v := range pp.FromNow {
			if n := len(ps.Changes); n == 0 || !ps.Changes[n-1].From.Equal(v.ValidFrom) {
				ps.Changes = append(ps.Changes, usage.PricesFrom{From: v.ValidFrom, ByMeter: matchesAt(pp, v.ValidFrom)})
			}
		}
		plans[planID] = ps
		planMeters[planID] = pp.Meters()
	}
	var stretches []usage.Stretch
	for _, st := range period.Stretches() {
		stretches = append(stretches, usage.Stretch{PlanID: st.PlanID, From: st.From, To: st.To})
	}
	windows := map[string][]usage.Window{}
	for meterID, ws := range period.UsageWindows(planMeters, coverage) {
		for _, w := range ws {
			windows[meterID] = append(windows[meterID], usage.Window{PlanID: w.PlanID, From: w.From, To: w.To})
		}
	}
	p, ok := usage.OpenPeriodOf(sub, stretches, windows, plans, period.BilledFrom)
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
