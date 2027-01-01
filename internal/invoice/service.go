// Package invoice stores invoices and does what an operator or a customer asks
// of one: create, issue, void, collect, record a payment, email and print it.
// Package billing creates the invoices for subscriptions.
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

// InvoiceNumberer gives the tenant's next invoice number, in the caller's
// transaction. A create that is rolled back gives its number back.
// *tenant.SettingsStore implements it.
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

// CreditNoteTotaler sums an invoice's issued credit notes. Each of them
// reverses its own share of the tax, so a void reverses only the rest. Drafts
// do not count: they have reversed nothing, and the void of their invoice
// voids them too. *creditnote.Service implements it.
type CreditNoteTotaler interface {
	IssuedCreditedCents(ctx context.Context, tenantID, invoiceID string) (int64, error)
}

// InvoiceTaxer works out the tax of an operator's draft at finalize.
// *billing.Engine implements it.
type InvoiceTaxer interface {
	// TaxInvoice returns the tax of inv and its lines, and changes nothing.
	// Its error is the answer to the operator: 422 for the customer's details,
	// 503 otherwise.
	TaxInvoice(ctx context.Context, tenantID string, inv domain.Invoice, lines []domain.InvoiceLineItem) (domain.InvoiceTax, error)
}

// TopupTaxer works out a top-up's tax when it is made. *billing.Engine
// implements it.
type TopupTaxer interface {
	// TaxTopup works out the tax of a top-up's line before the top-up is
	// stored. When it cannot, it returns the answer for the operator: 422 for
	// the customer's details, 503 otherwise.
	TaxTopup(ctx context.Context, tenantID, customerID, currency string, line domain.InvoiceLineItem) (domain.TopupTax, error)
}

// PaymentMethodReader reports which customers are ready to be charged: they
// have a Stripe customer and an active default card. The others are absent or
// false. The notices read it, for a page of invoices at once.
type PaymentMethodReader interface {
	PaymentReadyCustomers(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error)
}

// StripeReadiness reports whether the tenant's Stripe key for a mode can take
// a card: there is none, Stripe refused it, or it is connected.
// *payment.StripeClients implements it.
type StripeReadiness interface {
	KeyStateFor(ctx context.Context, tenantID string, livemode bool) (domain.StripeKeyState, error)
}

// CustomerReader reads customers. Create checks with Get that the customer is
// the tenant's (requireCustomer). The notices read with GetMany whether
// customers have an email address; an ID without a customer is absent.
// *customer.PostgresStore implements it.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
	GetMany(ctx context.Context, tenantID string, ids []string) ([]domain.Customer, error)
}

// SettingsReader reads the tenant's settings. Handler and BuildPDFContext use
// it for the seller's details on the PDF.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// TenantSettingsStore is the tenant's settings as Service uses them. Create
// takes from them the payment terms, zone, default currency, tax setting and
// invoice number of a new invoice. *tenant.SettingsStore implements it.
type TenantSettingsStore interface {
	SettingsReader
	InvoiceNumberer
}

// CreditReverser gives back the credit applied to an invoice that is voided.
// *credit.Service implements it.
type CreditReverser interface {
	// ReverseForInvoiceTx gives the credit back to the grants it came from, in
	// the void's transaction, and says what it did. Credit from a grant past
	// its expiry expires at once (ADR-132).
	ReverseForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber string) (domain.CreditReturn, error)
}

type Service struct {
	store Store
	// clock is the server's clock. Every action on an invoice has one time,
	// which is on ctx: the API sets it for a request (api.bindRequestTime),
	// and a scheduled job sets it for each invoice. Read it with
	// s.clock.Now(ctx), which gives that time, and the server's when ctx has
	// none. Two reads of the server's clock in one action could differ.
	clock           clock.Clock
	settings        TenantSettingsStore
	taxCommitter    TaxCommitter
	taxReverser     TaxReverser
	creditNotes     CreditNoteTotaler
	creditReverser  CreditReverser
	invoiceTaxer    InvoiceTaxer
	topupTaxer      TopupTaxer
	paymentMethods  PaymentMethodReader
	stripeReadiness StripeReadiness
	customerReader  CustomerReader
	customerSearch  CustomerSearcher
	topupCredit     TopupCreditReader
	paymentPages    PaymentPageReader
	cardRefusals    CardRefusalReader
	disputes        DisputeReader
	stripeRefunds   StripeRefunds
	creditApplier   CreditApplier
	currencyFacts   CustomerCurrencyFacts
	auditLogger     AuditLogger
	// collectionStopper stops collection at Stripe after a void. After an
	// offline payment it only expires the Checkout sessions.
	collectionStopper CollectionStopper
	// invoiceEmailOff is true when this server cannot send email (SMTP_HOST is
	// not set). The notices then offer no email.
	invoiceEmailOff bool
	// hostedPayOff is true when HOSTED_INVOICE_BASE_URL is not set. The hosted
	// invoice page then takes no payment, and the notices do not send anyone
	// there.
	hostedPayOff bool
}

// SetInvoiceEmailConfigured says whether this server can send email.
func (s *Service) SetInvoiceEmailConfigured(configured bool) { s.invoiceEmailOff = !configured }

// SetHostedPayConfigured says whether the hosted invoice page can take payment
// (HOSTED_INVOICE_BASE_URL is set).
func (s *Service) SetHostedPayConfigured(configured bool) { s.hostedPayOff = !configured }

// SetCollectionStopper sets what stops collection at Stripe after a void or an
// offline payment. *payment.Stripe implements it.
func (s *Service) SetCollectionStopper(p CollectionStopper) { s.collectionStopper = p }

// AuditLogger writes the audit rows of what is done to an invoice.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	// LogInTx writes the row in tx, so it commits with the change it records
	// or not at all (ADR-090).
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger sets the audit logger.
func (s *Service) SetAuditLogger(l AuditLogger) { s.auditLogger = l }

// CustomerCurrencyFacts returns the currencies that a manual invoice must
// agree with (ADR-100, ADR-129): the customer's billing profile's and their
// plan's. Each is "" when there is none. A failed read is an error, and never
// means "none". The api package implements it.
type CustomerCurrencyFacts interface {
	CustomerCurrencyFacts(ctx context.Context, tenantID, customerID string) (profileCurrency, planCurrency string, err error)
}

// SetCustomerCurrencyFacts sets where Create reads the customer's currencies.
func (s *Service) SetCustomerCurrencyFacts(f CustomerCurrencyFacts) { s.currencyFacts = f }

// NewService returns the invoice service. It panics without settings, because
// a manual invoice's terms, zone, currency and number come from them and have
// no default.
func NewService(store Store, clk clock.Clock, settings TenantSettingsStore) *Service {
	if settings == nil {
		panic("invoice.NewService: settings is required")
	}
	if clk == nil {
		clk = clock.Real()
	}
	return &Service{store: store, clock: clk, settings: settings}
}

// SetTaxCommitter sets what records the tax after a finalize.
func (s *Service) SetTaxCommitter(tc TaxCommitter) {
	s.taxCommitter = tc
}

// SetTaxReverser sets what reverses the tax after a void.
func (s *Service) SetTaxReverser(tr TaxReverser) {
	s.taxReverser = tr
}

// SetCreditNoteTotaler sets what sums the credit notes of a voided invoice.
func (s *Service) SetCreditNoteTotaler(c CreditNoteTotaler) {
	s.creditNotes = c
}

// SetCreditReverser sets what gives back applied credit on a void.
func (s *Service) SetCreditReverser(r CreditReverser) {
	s.creditReverser = r
}

// SetInvoiceTaxer sets what works out the tax at finalize.
func (s *Service) SetInvoiceTaxer(t InvoiceTaxer) {
	s.invoiceTaxer = t
}

// SetTopupTaxer sets what works out the tax of a new top-up.
func (s *Service) SetTopupTaxer(t TopupTaxer) {
	s.topupTaxer = t
}

// SetPaymentMethodReader sets where the notices read whether a customer has a
// card.
func (s *Service) SetPaymentMethodReader(r PaymentMethodReader) {
	s.paymentMethods = r
}

// CustomerSearcher returns the IDs of the customers whose name or email
// contains q, in any case. SQL cannot search them, because both columns are
// encrypted. *customer.PostgresStore implements it.
type CustomerSearcher interface {
	SearchIDsByNameOrEmail(ctx context.Context, tenantID, q string) ([]string, error)
}

// SetCustomerSearcher sets what finds customers for a search of invoices.
func (s *Service) SetCustomerSearcher(c CustomerSearcher) {
	s.customerSearch = c
}

// TopupCreditReader reads the amounts in the notices of a dispute on a top-up:
// its issued credit notes, what its payment has left to return, and its unused
// credit. at is the time of the action, and decides whether the grant has
// expired. *creditnote.Service implements it.
type TopupCreditReader interface {
	ListIssuedForInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
	ReadAmountLeftToReturn(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error)
	UnusedCredit(ctx context.Context, tenantID, invoiceID string, at time.Time) (int64, error)
}

// SetTopupCreditReader sets where the notices of a top-up's dispute read their
// amounts.
func (s *Service) SetTopupCreditReader(r TopupCreditReader) {
	s.topupCredit = r
}

// PaymentPageReader reports which invoices have a payment page that may still
// take the customer's money (domain.HostedCheckoutLiveSQL). A charge is
// refused by the same rule. The others are absent or false. *PostgresStore
// implements it.
type PaymentPageReader interface {
	PaymentPagesLive(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error)
}

// SetPaymentPageReader sets where the notices read whether a payment page is
// open.
func (s *Service) SetPaymentPageReader(r PaymentPageReader) {
	s.paymentPages = r
}

// CardRefusalReader reports where the bank refused a card in a way that the
// customer must act on: for good, or until they confirm the payment
// (domain.NeedsCustomerAction). It gives Stripe's decline code. *PostgresStore
// implements it.
//
// RetryBlockingDeclinesOnDefaultCards asks for each invoice about the
// customer's current default card. RetryBlockingDecline asks about one card on
// one invoice, before Collect charges it.
type CardRefusalReader interface {
	RetryBlockingDeclinesOnDefaultCards(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]string, error)
	RetryBlockingDecline(ctx context.Context, tenantID, invoiceID, stripePaymentMethodID string) (string, error)
}

// SetCardRefusalReader sets where the notices and Collect read refused cards.
func (s *Service) SetCardRefusalReader(r CardRefusalReader) {
	s.cardRefusals = r
}

// CardRefusedForGood returns Stripe's decline code when the bank refused this
// card for good on this invoice, else "". Collect asks before it charges. A
// decline that asks the customer to confirm the payment returns "".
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

// DisputeReader reads the disputes on invoices' payments. *PostgresStore
// implements it, and records them from the charge.dispute.* webhooks.
type DisputeReader interface {
	ListDisputesByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error)
	NoticeDisputesByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.InvoiceDispute, error)
}

// SetDisputeReader sets where disputes are read.
func (s *Service) SetDisputeReader(r DisputeReader) {
	s.disputes = r
}

// ListDisputes returns the invoice's card disputes, oldest first.
func (s *Service) ListDisputes(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error) {
	return s.disputes.ListDisputesByInvoice(ctx, tenantID, invoiceID)
}

// StripeRefunds reads and dismisses the refunds that were made in Stripe
// outside Hardcount (ADR-134). *creditnote.Service implements it, because a
// refund belongs to a credit note.
type StripeRefunds interface {
	ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	StripeRefundsNeedingReview(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error)
	DismissStripeRefund(ctx context.Context, tenantID, invoiceID, stripeRefundID, note string) (domain.InvoiceStripeRefund, error)
}

// SetStripeRefunds sets where refunds made in Stripe are read.
func (s *Service) SetStripeRefunds(r StripeRefunds) {
	s.stripeRefunds = r
}

// ListStripeRefunds returns the refunds made in Stripe outside Hardcount on
// the invoice's payments, the oldest first.
func (s *Service) ListStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	return s.stripeRefunds.ListStripeRefunds(ctx, tenantID, invoiceID)
}

// ListInvoiceStripeRefunds is ListStripeRefunds, but returns errs.ErrNotFound
// when the tenant has no such invoice in this mode.
func (s *Service) ListInvoiceStripeRefunds(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return nil, err
	}
	return s.ListStripeRefunds(ctx, tenantID, invoiceID)
}

// DismissStripeRefund records that the operator dealt with a flagged refund
// outside Hardcount. It returns errs.ErrNotFound when there is no such
// invoice, or no such refund on it.
func (s *Service) DismissStripeRefund(ctx context.Context, tenantID, invoiceID, stripeRefundID, note string) (domain.InvoiceStripeRefund, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return domain.InvoiceStripeRefund{}, err
	}
	return s.stripeRefunds.DismissStripeRefund(ctx, tenantID, invoiceID, stripeRefundID, note)
}

// ListInvoiceDisputes is ListDisputes, but returns errs.ErrNotFound when the
// tenant has no such invoice in this mode.
func (s *Service) ListInvoiceDisputes(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error) {
	if _, err := s.store.Get(ctx, tenantID, invoiceID); err != nil {
		return nil, err
	}
	return s.ListDisputes(ctx, tenantID, invoiceID)
}

// SetCustomerReader sets where customers are read.
func (s *Service) SetCustomerReader(r CustomerReader) {
	s.customerReader = r
}

// SetStripeReadiness sets what reports whether a Stripe key can take a card.
func (s *Service) SetStripeReadiness(c StripeReadiness) {
	s.stripeReadiness = c
}

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	inv, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	return s.attachAttention(ctx, inv), nil
}

// CreditApplier pays an invoice from the customer's credit. The ledger and the
// invoice's amount due change together. *credit.Service implements it.
type CreditApplier interface {
	ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, amountCents int64, at time.Time, invoiceNumber ...string) (int64, error)
}

// SetCreditApplier sets what applies credit in CollectFromCredit (ADR-088).
func (s *Service) SetCreditApplier(c CreditApplier) {
	s.creditApplier = c
}

// CollectFromCredit pays a usage invoice from its customer's credit as of
// asOf, or marks any invoice with nothing due as paid. The credit store
// applies credit only to a finalized usage invoice. It returns:
//
//   - the paid invoice, when this call paid it;
//   - the invoice, when money is still due;
//   - an error marked domain.ErrCreditNotApplied, when the credit could not be
//     applied;
//   - zeroDueRefusal's refusal, or any other error.
//
// Errors keep their cause, so that a caller can tell a stopped transaction
// (ADR-136) from a refusal. The caller may hold the charge hold or not.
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

// ClaimManualCollect takes the invoice's charge hold for Collect payment
// (Store.ClaimManualCollect).
func (s *Service) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.store.ClaimManualCollect(ctx, tenantID, id)
}

// ReleaseChargeHold releases the hold that Collect took, when it sent no
// charge. After ChargeInvoiceNow is called the hold belongs to the charge,
// which keeps it while the result is unknown.
func (s *Service) ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error {
	return s.store.ReleaseChargeHold(ctx, tenantID, id, hold)
}

// ChargeHoldState reads the charge hold without a lock. Use it only to explain
// a refusal.
func (s *Service) ChargeHoldState(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error) {
	return s.store.ChargeHoldState(ctx, tenantID, id)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.Invoice, int, error) {
	// Find the customers first, because the query cannot search them
	// (CustomerSearcher).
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

// ListChargeAttempts returns the invoice's charge attempts, the oldest first
// (ADR-102).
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

// GetByPublicToken returns the invoice of a hosted page's token, and its mode.
// The caller must set that mode on ctx before it reads anything else. The
// invoice has its BillingPeriodDisplay, which the PDF prints, and no
// Attention, because the page does not show it.
func (s *Service) GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error) {
	inv, livemode, err := s.store.GetByPublicToken(ctx, token)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	// Reading the tenant's zone needs a mode on ctx, so use the invoice's.
	var tenantLoc *time.Location
	inv.BillingPeriodDisplay = s.periodDisplay(postgres.WithLivemode(ctx, livemode), inv, &tenantLoc)
	return inv, livemode, nil
}

// SetPublicToken replaces the hosted page's token (Store.SetPublicToken).
func (s *Service) SetPublicToken(ctx context.Context, tenantID, invoiceID, token string) error {
	return s.store.SetPublicToken(ctx, tenantID, invoiceID, token)
}
