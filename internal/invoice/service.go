package invoice

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// InvoiceNumberer allocates the next invoice number for a tenant, on the
// caller's transaction. Uniqueness is the numberer's responsibility. Create
// takes the number on the transaction that inserts the invoice, so a
// rolled-back create frees it. Satisfied by *tenant.SettingsStore.
type InvoiceNumberer interface {
	NextInvoiceNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error)
}

// TaxCommitter records a finalized invoice's tax at Stripe Tax
// (billing.Engine.CommitTax). A failure does not undo the finalize:
// RetryPendingTaxCommit commits the tax later.
type TaxCommitter interface {
	CommitTax(ctx context.Context, tenantID, invoiceID, calculationID string) error
}

// TaxReverser reverses a voided invoice's committed tax at Stripe Tax
// (billing.Engine.ReverseTax). Without it Stripe's tax reports would still count
// the voided sale. A failure does not undo the void: RetryPendingTaxReversal
// reverses the tax later.
type TaxReverser interface {
	ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error)
}

// CreditNoteTotaler reports the sum of ISSUED credit-note totals against an
// invoice — the credit notes that reversed (or will reverse, under their own
// reference) their slice of its tax. On a void, reverseInvoiceTax reverses
// exactly the gross no credit note covers (total − issued), which is correct
// even when customer credit was applied to the invoice (applied credit reduces
// amount_due without reversing tax). A DRAFT credit
// note is not counted: it has reversed nothing, and once its invoice is voided
// it is voided too without ever issuing. Satisfied by *creditnote.Service.
type CreditNoteTotaler interface {
	IssuedCreditedCents(ctx context.Context, tenantID, invoiceID string) (int64, error)
}

// InvoiceTaxer works out the tax of an operator's draft at finalize. Satisfied
// by billing.Engine.
type InvoiceTaxer interface {
	// TaxInvoice returns the tax of inv and its lines and changes nothing on
	// the invoice. Its error is the answer to the operator: 422 for the
	// customer's details, 503 otherwise.
	TaxInvoice(ctx context.Context, tenantID string, inv domain.Invoice, lines []domain.InvoiceLineItem) (domain.InvoiceTax, error)
}

// TopupTaxer works out a top-up's tax at its create. Satisfied by
// billing.Engine, which owns the tax provider.
type TopupTaxer interface {
	// TaxTopup prices a top-up's line before the top-up is stored, and
	// refuses when the tax provider cannot answer: 422 for the customer's
	// details, 503 otherwise. Nothing is stored either way.
	TaxTopup(ctx context.Context, tenantID, customerID, currency string, line domain.InvoiceLineItem) (domain.TopupTax, error)
}

// PaymentMethodReader is the narrow lookup the attention classifier
// uses to decide between no_payment_method (the operator can act on it) and
// payment_scheduled. Satisfied by the api package's
// composite payment-setup store — kept as a local interface so this
// package doesn't import internal/payment.
//
// Batch-shaped so a list page reads every row's customer in one go (issue
// #1142); a single invoice is a batch of one. A customer is ready when its
// payment setup is ready (an active default payment method) AND it has a
// Stripe customer to charge. Customers not ready are absent or false.
type PaymentMethodReader interface {
	PaymentReadyCustomers(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error)
}

// StripeChecker reports whether a tenant's Stripe key for a mode can take a
// card: none is stored, Stripe refused it, or it is connected. The
// needs-attention notices, a top-up's email and a customer's credit purchase
// read it. Implemented by *payment.StripeClients via KeyStateFor.
type StripeChecker interface {
	KeyStateFor(ctx context.Context, tenantID string, livemode bool) (domain.StripeKeyState, error)
}

// CustomerReader reads the full customer record. Two consumers:
//   - Create checks the customer is in the caller's tenant and mode
//     (requireCustomer).
//   - attachAttention reads the customer's email presence to pick the honest
//     no_payment_method banner variant (emailed-a-link vs no-address).
//
// Satisfied by *customer.PostgresStore. GetMany is the attention read: one
// query for a whole list page (issue #1142); ids with no row are absent.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
	GetMany(ctx context.Context, tenantID string, ids []string) ([]domain.Customer, error)
}

// TenantSettingsReader reads tenant settings. Handler and BuildPDFContext read
// them for the PDF's company info; Service reads them through
// TenantSettingsStore.
type TenantSettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// TenantSettingsStore is the tenant's settings as Service uses them. Create
// reads them for a manual invoice: with no explicit net term it uses the
// tenant's configured terms, 0 included — the same resolution as the billing
// engine's invoices — and it takes the tenant's billing zone, its default
// currency, and whether the invoice's prices include tax. An invoice with no
// zone of its own is shown in the tenant's. Create takes the invoice number
// from it, on the transaction that inserts the invoice.
// *tenant.SettingsStore is the one implementation.
type TenantSettingsStore interface {
	TenantSettingsReader
	InvoiceNumberer
}

// CreditReverser hands back the credit applied to an invoice when it is voided,
// on the void's transaction, so the two commit together. Satisfied by
// *credit.Service, which this package may not import.
type CreditReverser interface {
	// ReverseForInvoiceTx hands the invoice's applied credit back to the
	// blocks it was drawn from (ADR-132) and says what it did: a share
	// whose grant is past expiry expires at once.
	ReverseForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber string) (domain.CreditReturn, error)
}

type Service struct {
	store Store
	// clock is the server's clock: the router's clk, the one the engine
	// bills by. Every invoice action runs on a time bound before it reaches
	// the service: a request's by the API (api.bindRequestTime), with one
	// read of the server's clock; a job's row, its own. Each entry point
	// keeps that time. Work that arrives with no instant bound (a job's row)
	// reads this clock once (clock.EnsureEffectiveNow).
	// Without that read, two reads of the time in one action could differ,
	// and a store's stamp could fall on another time than the action's.
	clock          clock.Clock
	settings       TenantSettingsStore
	taxCommitter   TaxCommitter
	taxReverser    TaxReverser
	creditNotes    CreditNoteTotaler
	creditReverser CreditReverser
	invoiceTaxer   InvoiceTaxer
	topupTaxer     TopupTaxer
	paymentMethods PaymentMethodReader
	stripeChecker  StripeChecker
	customerReader CustomerReader
	customerSearch CustomerSearcher
	topupCredit    TopupCreditReader
	paymentPages   PaymentPageReader
	cardRefusals   CardRefusalReader
	disputes       DisputeReader
	stripeRefunds  StripeRefunds
	creditApplier  CreditApplier
	currencyFacts  CustomerCurrencyFacts
	audit          AuditLogger
	// collectionStopper is AfterVoid's Stripe leg. It also expires the
	// Checkout sessions after an offline payment.
	collectionStopper CollectionStopper
	// invoiceEmailOff is true when this server cannot send email at all
	// (SMTP_HOST unset), so the collector's invoice email for an invoice no
	// card can pay is refused. Read by the no-payment-method, unpaid top-up
	// and customer-must-confirm notices. Zero value: sending works.
	invoiceEmailOff bool
	// hostedPayOff is true when this server has no HOSTED_INVOICE_BASE_URL,
	// so the hosted invoice page takes no payment. Read only by the
	// payment-failure notices. Zero value: the page takes payment.
	hostedPayOff bool
	// setupLinkCopyOff is true when this server has no CUSTOMER_PORTAL_URL,
	// so the customer page can't make a setup link to copy. Read only by the
	// no-payment-method notice. Zero value: it can.
	setupLinkCopyOff bool
}

// SetInvoiceEmailConfigured records whether this server can send email
// (SMTP), so a notice offers or promises an email only when it can be sent.
func (s *Service) SetInvoiceEmailConfigured(configured bool) { s.invoiceEmailOff = !configured }

// SetHostedPayConfigured records whether the hosted invoice page can take
// payment (HOSTED_INVOICE_BASE_URL is set), so the payment-failure notices
// send the operator to that page only when it works.
func (s *Service) SetHostedPayConfigured(configured bool) { s.hostedPayOff = !configured }

// SetSetupLinkCopyConfigured records whether the customer page can make a
// setup link to copy (CUSTOMER_PORTAL_URL is set), so the no-payment-method
// notice offers that only when it works.
func (s *Service) SetSetupLinkCopyConfigured(configured bool) { s.setupLinkCopyOff = !configured }

// SetCollectionStopper wires the Stripe leg every committed void runs
// (AfterVoid): expire the invoice's live Checkout sessions, then cancel its
// PaymentIntent. A committed offline payment runs the session expiry alone.
// Satisfied by *payment.Stripe.
func (s *Service) SetCollectionStopper(p CollectionStopper) { s.collectionStopper = p }

// AuditLogger is the narrow audit-write interface the service uses to
// record state-changing operations that are reachable from multiple
// entry points. Same pattern as subscription.Service — single canonical
// audit row regardless of which path triggered the transition.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	// LogInTx writes the audit row on tx (ADR-090), so it commits with the
	// change it records or not at all.
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger wires the audit logger.
func (s *Service) SetAuditLogger(l AuditLogger) { s.audit = l }

// CustomerCurrencyFacts reads the stored facts a manual invoice's currency
// must agree with (ADR-100, ADR-129): the customer's billing-profile currency
// ("" when there is no profile or it sets none) and the currency of the
// customer's plan ("" when they have none). Plain strings, so this package
// imports neither the customer nor the subscription domain; the adapter lives
// in internal/api. A read error is returned, never read as "no fact".
type CustomerCurrencyFacts interface {
	CustomerCurrencyFacts(ctx context.Context, tenantID, customerID string) (profileCurrency, planCurrency string, err error)
}

// SetCustomerCurrencyFacts wires the currency facts Create checks a manual
// invoice against.
func (s *Service) SetCustomerCurrencyFacts(f CustomerCurrencyFacts) { s.currencyFacts = f }

// NewService builds the invoice service on the tenant's settings, which
// decide a manual invoice's terms, zone, currency and number, and the zone an
// invoice with none of its own is shown in. They are required: there is no
// default to fall back to, so a nil settings panics where the service is
// built.
func NewService(store Store, clk clock.Clock, settings TenantSettingsStore) *Service {
	if settings == nil {
		panic("invoice.NewService: settings is required")
	}
	if clk == nil {
		clk = clock.Real()
	}
	return &Service{store: store, clock: clk, settings: settings}
}

// SetTaxCommitter wires the tax commit after a finalize: billing.Engine.
func (s *Service) SetTaxCommitter(tc TaxCommitter) {
	s.taxCommitter = tc
}

// SetTaxReverser wires the tax reversal after a void: billing.Engine.
func (s *Service) SetTaxReverser(tr TaxReverser) {
	s.taxReverser = tr
}

// SetCreditNoteTotaler wires the credit-note totals that the tax reversal of
// a voided invoice subtracts.
func (s *Service) SetCreditNoteTotaler(c CreditNoteTotaler) {
	s.creditNotes = c
}

// SetCreditReverser wires the return of applied credit on a void:
// *credit.Service.
func (s *Service) SetCreditReverser(r CreditReverser) {
	s.creditReverser = r
}

// SetInvoiceTaxer wires the tax of an operator's draft at its finalize:
// billing.Engine.
func (s *Service) SetInvoiceTaxer(t InvoiceTaxer) {
	s.invoiceTaxer = t
}

// SetTopupTaxer wires the tax at a top-up's create: billing.Engine.
func (s *Service) SetTopupTaxer(t TopupTaxer) {
	s.topupTaxer = t
}

// SetPaymentMethodReader wires the customer payment-setup lookup used
// by the attention classifier to tell no_payment_method from
// payment_scheduled.
func (s *Service) SetPaymentMethodReader(r PaymentMethodReader) {
	s.paymentMethods = r
}

// CustomerSearcher finds the customers an invoice search names: the ids of
// the customers whose name or email contains q, case-insensitive. The
// customer store matches after decrypting, because both columns are
// encrypted at rest and SQL cannot match them. Satisfied by
// *customer.PostgresStore (SearchIDsByNameOrEmail).
type CustomerSearcher interface {
	SearchIDsByNameOrEmail(ctx context.Context, tenantID, q string) ([]string, error)
}

// SetCustomerSearcher wires the customer lookup behind invoice search
// (List with a Search).
func (s *Service) SetCustomerSearcher(c CustomerSearcher) {
	s.customerSearch = c
}

// TopupCreditReader reads what the dispute notices on a top-up show: its issued
// credit notes, which the lost notice reads the loss's note from; what its
// payment's documents still leave to return (ReadAmountLeftToReturn), which
// says whether a loss with no note returned money no credit note records; and
// its unused credit, which the open-chargeback notice states. Satisfied by
// *creditnote.Service; declared consumer-side, since invoice may not import
// creditnote (internal/arch/boundaries_test.go). `at` is the action's time, so
// the grant's expiry is judged as the drawdown judges it.
type TopupCreditReader interface {
	ListIssuedForInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
	ReadAmountLeftToReturn(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error)
	UnusedCredit(ctx context.Context, tenantID, invoiceID string, at time.Time) (int64, error)
}

// SetTopupCreditReader wires the reads behind a top-up's dispute notices.
func (s *Service) SetTopupCreditReader(r TopupCreditReader) {
	s.topupCredit = r
}

// PaymentPageReader reports whether an invoice has a hosted payment page that
// may still take the customer's money (domain.HostedCheckoutLiveSQL, the rule
// the charge claims refuse on). Satisfied by *PostgresStore. Batch-shaped so
// a list page costs one read (issue #1142); invoices without a live page are
// absent or false.
type PaymentPageReader interface {
	PaymentPagesLive(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error)
}

// SetPaymentPageReader wires the payment-page lookup for the attention banner.
func (s *Service) SetPaymentPageReader(r PaymentPageReader) {
	s.paymentPages = r
}

// CardRefusalReader reports, for a page of invoices, the ones where the bank
// refused the customer's current default card in a way the customer must act
// on: invoice id → Stripe's decline code, a hard decline (#966) or
// authentication_required (domain.NeedsCustomerAction). Satisfied by
// *PostgresStore (RetryBlockingDeclinesOnDefaultCards). RetryBlockingDecline
// asks the same of one invoice and one card: the card a Collect is about to
// charge.
type CardRefusalReader interface {
	RetryBlockingDeclinesOnDefaultCards(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]string, error)
	RetryBlockingDecline(ctx context.Context, tenantID, invoiceID, stripePaymentMethodID string) (string, error)
}

// SetCardRefusalReader wires the refused-card lookup for the attention
// banner and Collect's refusal.
func (s *Service) SetCardRefusalReader(r CardRefusalReader) {
	s.cardRefusals = r
}

// CardRefusedForGood returns Stripe's decline code when the bank refused this
// card for good on this invoice (a hard decline, #966), else "". Collect asks
// before it charges: the card cannot succeed, and the card networks charge
// merchants for retrying it. A decline that asks the customer to confirm the
// payment is not a refusal, and returns "".
func (s *Service) CardRefusedForGood(ctx context.Context, tenantID, invoiceID, stripePaymentMethodID string) (string, error) {
	code, err := s.cardRefusals.RetryBlockingDecline(ctx, tenantID, invoiceID, stripePaymentMethodID)
	if err != nil {
		return "", err
	}
	if !domain.IsHardDecline(code) {
		return "", nil
	}
	return code, nil
}

// DisputeReader reads the card disputes Stripe reported against invoices
// (#979). Satisfied by *PostgresStore, which also records them from the
// charge.dispute.* webhooks.
type DisputeReader interface {
	ListDisputesByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error)
	NoticeDisputesByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.InvoiceDispute, error)
}

// SetDisputeReader wires the dispute records behind the dispute notices, the
// timeline's dispute rows and GET /v1/invoices/{id}/disputes.
func (s *Service) SetDisputeReader(r DisputeReader) {
	s.disputes = r
}

// ListDisputes returns the invoice's card disputes, oldest first.
func (s *Service) ListDisputes(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error) {
	return s.disputes.ListDisputesByInvoice(ctx, tenantID, invoiceID)
}

// StripeRefunds reads and dismisses the refunds made in Stripe outside
// Hardcount on invoices' payments (ADR-134). The credit-note domain owns them
// (a refund is a leg of a credit note); creditnote.Service satisfies it,
// wired by the composition root.
type StripeRefunds interface {
	ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	StripeRefundsNeedingReview(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error)
	DismissStripeRefund(ctx context.Context, tenantID, invoiceID, stripeRefundID, note string) (domain.InvoiceStripeRefund, error)
}

// SetStripeRefunds wires the refunds behind the refunded_in_stripe notice,
// the timeline's refund rows and the invoice's stripe-refunds routes.
func (s *Service) SetStripeRefunds(r StripeRefunds) {
	s.stripeRefunds = r
}

// ListStripeRefunds returns the refunds made in Stripe outside Hardcount on
// the invoice's payments, oldest first.
func (s *Service) ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	return s.stripeRefunds.ListStripeRefunds(ctx, tenantID, invoiceID)
}

// ListInvoiceStripeRefunds is ListStripeRefunds for one invoice the caller
// names: errs.ErrNotFound when the invoice does not exist in this tenant and
// mode.
func (s *Service) ListInvoiceStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return nil, err
	}
	return s.ListStripeRefunds(ctx, tenantID, invoiceID)
}

// DismissStripeRefund records that the operator handled a refund made in
// Stripe, flagged on this invoice, outside Hardcount. errs.ErrNotFound when
// the invoice or the refund does not exist on it.
func (s *Service) DismissStripeRefund(ctx context.Context, tenantID, invoiceID, stripeRefundID, note string) (domain.InvoiceStripeRefund, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	return s.stripeRefunds.DismissStripeRefund(ctx, tenantID, invoiceID, stripeRefundID, note)
}

// ListInvoiceDisputes is ListDisputes for one invoice the caller names:
// errs.ErrNotFound when the invoice does not exist in this tenant and mode.
func (s *Service) ListInvoiceDisputes(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return nil, err
	}
	return s.ListDisputes(ctx, tenantID, invoiceID)
}

// SetCustomerReader wires the customer lookup used to (a) check the customer
// at Create and (b) pick the no-PM banner variant from email presence at read.
func (s *Service) SetCustomerReader(r CustomerReader) {
	s.customerReader = r
}

// SetStripeChecker wires the StripeChecker.
func (s *Service) SetStripeChecker(c StripeChecker) {
	s.stripeChecker = c
}

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	return s.attachAttention(ctx, inv), nil
}

// CreditApplier drains a customer's credit balance against an invoice —
// atomic ledger debit + amount_due reduction. Satisfied by credit.Service;
// kept as a local interface so this package doesn't import internal/credit
// (same pattern as PaymentMethodReader).
type CreditApplier interface {
	ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, amountCents int64, at time.Time, invoiceNumber ...string) (int64, error)
}

// SetCreditApplier wires the credit-balance drain that CollectFromCredit
// uses on a usage invoice (ADR-088).
func (s *Service) SetCreditApplier(c CreditApplier) {
	s.creditApplier = c
}

// CollectFromCredit collects a usage invoice from its customer's credit as
// of asOf, or settles any invoice with nothing due. When money is due, it
// applies the credit (the credit store applies it only to a finalized usage
// invoice) and reads the invoice again. If nothing is due after that, it marks the
// invoice paid through the store's SettleZeroDue. It returns:
//   - the paid row, when this call paid it;
//   - the row, when money is still due;
//   - the credit apply's error, marked domain.ErrCreditNotApplied;
//   - the settle's refusal (zeroDueRefusal), or any other error.
//
// Errors keep their cause, so a caller can tell a lost deadlock (ADR-136)
// from a refusal.
//
// The caller may hold the charge claim or not: the settle reads no hold.
func (s *Service) CollectFromCredit(ctx context.Context, tenantID, id string, asOf time.Time) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.AmountDueCents > 0 {
		if _, err := s.creditApplier.ApplyToInvoiceAt(ctx, tenantID, inv.CustomerID, inv.ID, inv.AmountDueCents, asOf, inv.InvoiceNumber); err != nil {
			return domain.Invoice{}, fmt.Errorf("%w: %w", domain.ErrCreditNotApplied, err)
		}
		if inv, err = s.store.Get(ctx, tenantID, id); err != nil {
			return domain.Invoice{}, err
		}
	}
	if inv.AmountDueCents > 0 {
		return inv, nil
	}
	return s.store.SettleZeroDue(ctx, tenantID, id, asOf)
}

// ClaimManualCollect takes the per-invoice charge hold for the
// operator's Collect Payment action — the same hold the auto-charge sweep
// takes, so no two initiators charge one invoice
// concurrently (2026-07-21 snapshot-race audit). The zero ChargeHold = the
// claim was refused: another charge's hold is live (ADR-127), a hosted page
// is live, or the invoice left the chargeable state. It takes an ended hold
// and moves the charge counter.
func (s *Service) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.store.ClaimManualCollect(ctx, tenantID, id)
}

// ReleaseChargeHold frees the hold Collect took, on Collect's paths that
// sent no charge: a gate failed after the claim, or credits settled the
// invoice, before ChargeInvoiceNow was called. Once ChargeInvoiceNow is
// called, the charger owns the hold: it keeps it after an unclear outcome,
// because the call may have reached Stripe (see Store.ReleaseChargeHold).
func (s *Service) ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error {
	return s.store.ReleaseChargeHold(ctx, tenantID, id, hold)
}

// ChargeHoldState reads the invoice's charge hold outside any lock. It words
// a refused claim; it is never a gate.
func (s *Service) ChargeHoldState(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error) {
	return s.store.ChargeHoldState(ctx, tenantID, id)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.Invoice, int, error) {
	// A search matches the invoice number, or the customer's name or email.
	// The customers are matched first, by the customer store (see
	// CustomerSearcher); the invoice query takes their ids.
	if strings.TrimSpace(filter.Search) != "" {
		ids, err := s.customerSearch.SearchIDsByNameOrEmail(ctx, filter.TenantID, filter.Search)
		if err != nil {
			return nil, 0, fmt.Errorf("search customers by name or email: %w", err)
		}
		filter.SearchCustomerIDs = ids
	}
	invs, total, err := s.store.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	return s.attachAttentionAll(ctx, invs), total, nil
}

// ListChargeAttempts returns the invoice's ADR-102 charge-attempt
// facts, oldest first — the timeline's billing-axis payment rows.
func (s *Service) ListChargeAttempts(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceChargeAttempt, error) {
	return s.store.ListChargeAttemptsByInvoice(ctx, tenantID, invoiceID)
}

func (s *Service) GetWithLineItems(ctx context.Context, tenantID, id string) (domain.Invoice, []domain.InvoiceLineItem, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, nil, err
	}
	items, err := s.store.ListLineItems(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, nil, err
	}
	return s.attachAttention(ctx, inv), items, nil
}

// GetByPublicToken resolves a hosted-invoice-URL token to the invoice and
// its livemode, for the public hosted-invoice handler, which has no tenant
// context until it knows the invoice. The invoice carries its
// BillingPeriodDisplay (the page's PDF prints it) and nothing else derived:
// no attention, which the public page does not show. The page decides its
// time from the invoice and reads what it shows itself. The store method
// uses TxBypass; the livemode return is what the handler pins on the request
// context for every downstream RLS-scoped read.
func (s *Service) GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error) {
	inv, livemode, err := s.store.GetByPublicToken(ctx, token)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	// The period's display reads the tenant's timezone under TxTenant when
	// the invoice has none of its own, and TxTenant refuses a ctx with no
	// mode: pin the invoice's.
	var tenantLoc *time.Location
	inv.BillingPeriodDisplay = s.periodDisplay(postgres.WithLivemode(ctx, livemode), inv, &tenantLoc)
	return inv, livemode, nil
}

// SetPublicToken persists a rotated public_token on an invoice that is
// not a draft, or on a top-up.
// Exposed on the service so the operator rotate-public-token endpoint
// (T0-17.4) can delegate without reaching past the service boundary.
func (s *Service) SetPublicToken(ctx context.Context, tenantID, invoiceID, token string) error {
	return s.store.SetPublicToken(ctx, tenantID, invoiceID, token)
}
