package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Creating an invoice or a top-up from what the operator or the API sends.

// ErrCurrencyUnavailable is a Create whose currency could not be read. It is
// retryable; the handler answers 503 rather than guess a currency.
var ErrCurrencyUnavailable = errors.New("could not read the customer's billing currency")

// resolveCurrency is a manual invoice's currency (ADR-100, ADR-129). An
// explicit one must agree with the customer's stored facts: the billing
// profile's currency when set, and their plan's currency. An empty one takes
// the profile's, then the plan's, then the workspace default, in the order
// the engine stamps a cycle invoice (Engine.invoiceCurrency); the result is
// then held to the same
// facts. A customer with neither fact may be invoiced in any allowed
// currency. A credit pays only invoices in its own currency, so an invoice in
// a currency the customer is not billed in would sell credit (a commit line)
// or take a payment that none of the customer's other money can meet.
func (s *Service) resolveCurrency(ctx context.Context, tenantID, customerID, requested, workspaceDefault string) (string, error) {
	profile, plan, err := s.currencyFacts.CustomerCurrencyFacts(ctx, tenantID, customerID)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrCurrencyUnavailable, err)
	}
	profile = strings.ToUpper(strings.TrimSpace(profile))
	plan = strings.ToUpper(strings.TrimSpace(plan))
	currency := requested
	switch {
	case currency != "":
	case profile != "":
		currency = profile
	case plan != "":
		currency = plan
	default:
		currency = strings.ToUpper(strings.TrimSpace(workspaceDefault))
	}
	if err := domain.ValidateCurrency(currency); err != nil {
		return "", err
	}
	conflict := func(fact, source string) error {
		return errs.InvalidState(fmt.Sprintf(
			"this customer is billed in %s (%s); a manual invoice uses the customer's currency, so it cannot be in %s",
			fact, source, currency)).WithCode("customer_currency_conflict")
	}
	if profile != "" && profile != currency {
		return "", conflict(profile, "billing profile")
	}
	if plan != "" && plan != currency {
		return "", conflict(plan, "subscription plan")
	}
	return currency, nil
}

// requireCustomer confirms the customer exists in the caller's tenant and
// mode. The foreign key on invoices.customer_id is on the id alone and
// foreign-key checks do not apply row-level security, so the insert would
// accept another tenant's or the other mode's customer.
func (s *Service) requireCustomer(ctx context.Context, tenantID, customerID string) error {
	_, err := s.customerReader.Get(ctx, tenantID, customerID)
	if errors.Is(err, errs.ErrNotFound) {
		return errs.NotFound("customer")
	}
	if err != nil {
		return fmt.Errorf("read customer: %w", err)
	}
	return nil
}

type CreateInput struct {
	CustomerID         string    `json:"customer_id"`
	Currency           string    `json:"currency"`
	BillingPeriodStart time.Time `json:"billing_period_start"`
	BillingPeriodEnd   time.Time `json:"billing_period_end"`
	// NetPaymentTermDays is a pointer so the service can distinguish
	// "omitted" (nil → fall back to the tenant's configured net terms, then
	// 30) from an explicit 0 ("Due on receipt" — a valid choice the composer
	// offers). A plain int conflated the two, silently turning Due-on-receipt
	// into Net 30.
	NetPaymentTermDays *int   `json:"net_payment_term_days,omitempty"`
	Memo               string `json:"memo,omitempty"`
	// LineItems are the invoice's lines, at least one. They are saved with the
	// invoice in one transaction and never change after it.
	LineItems []LineItemInput `json:"line_items"`
	// customerStarted marks a top-up the customer started from their cost
	// link (StartCustomerTopup). Unexported, so no request body can set it.
	customerStarted bool
}

// Create creates a one-off draft invoice. Every instant it stamps is the one
// its caller bound on ctx.
func (s *Service) Create(ctx context.Context, tenantID string, input CreateInput) (domain.Invoice, error) {
	if input.CustomerID == "" {
		return domain.Invoice{}, errs.Required("customer_id")
	}
	if err := s.requireCustomer(ctx, tenantID, input.CustomerID); err != nil {
		return domain.Invoice{}, err
	}
	if len(input.LineItems) == 0 {
		return domain.Invoice{}, errs.Invalid("line_items", "an invoice needs at least one line")
	}

	// Uppercase ISO-4217 — the canonical case across the system: the tenant
	// default currency is "USD" (tenant.DefaultSettings) and the analytics
	// revenue-by-currency queries filter with a case-SENSITIVE
	// `currency = $1` against it, so a stored "usd" would silently drop out
	// of revenue/at-risk sums. The store insert normalizes again as the
	// single chokepoint for all callers (incl. the cycle engine's "usd"
	// fallback); doing it here too keeps the in-memory struct consistent.
	// An explicit currency is allowlist-validated before anything is read:
	// it catches typos and the zero-decimal class (ADR-100) before an
	// unchargeable or 100x-mischarged label reaches Stripe.
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))
	if currency != "" {
		if err := domain.ValidateCurrency(currency); err != nil {
			return domain.Invoice{}, err
		}
	}

	// Read tenant settings once, for the default Net terms, the billing
	// timezone, the workspace currency and the tax terms. A read failure
	// fails the create rather than guessing Net 30 (P24), a zone, a currency
	// or the tax terms.
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		// With no currency in the request this read may hold the one to
		// use (the workspace default), so it is the documented, retryable
		// 503 currency_unavailable.
		if currency == "" {
			return domain.Invoice{}, fmt.Errorf("%w: read tenant settings: %v", ErrCurrencyUnavailable, err)
		}
		return domain.Invoice{}, fmt.Errorf("read tenant settings: %w", err)
	}
	// The customer's currency (ADR-100, ADR-129): an explicit one must agree
	// with the stored facts, an empty one is taken from them.
	currency, err = s.resolveCurrency(ctx, tenantID, input.CustomerID, currency, ts.DefaultCurrency)
	if err != nil {
		return domain.Invoice{}, err
	}
	// The org billing timezone is stamped on the invoice at create, as every
	// engine writer does (ADR-077). Without it the PDF, hosted page and
	// invoice email render Issued/Due/Paid dates in UTC while the period and
	// the dashboard use the tenant zone, so the two disagree near midnight.
	billingLoc := domain.LoadLocationOrUTC(ts.Timezone)

	// Resolve net payment terms. An explicit value (including 0 = "Due on
	// receipt") is honored verbatim; a negative value is clamped to 0. When
	// omitted, the tenant's configured terms apply, 0 included, as on every
	// engine invoice.
	var netDays int
	if input.NetPaymentTermDays != nil {
		netDays = max(*input.NetPaymentTermDays, 0)
	} else {
		if ts.NetPaymentTerms < 0 {
			return domain.Invoice{}, fmt.Errorf("tenant net payment terms is negative (%d)", ts.NetPaymentTerms)
		}
		netDays = ts.NetPaymentTerms
	}

	// The create runs on the request's instant: the store's created_at reads
	// it as the period, issue and due dates do.
	now := s.clock.Now(ctx)

	// Validate and build every line before the create transaction opens.
	// That transaction holds the tenant's number row until it commits, so
	// it runs only the writes.
	items := make([]domain.InvoiceLineItem, 0, len(input.LineItems))
	var subtotal int64
	for i, liInput := range input.LineItems {
		li, err := buildLineItem(liInput, currency)
		if err != nil {
			return domain.Invoice{}, fmt.Errorf("line item %d: %w", i+1, err)
		}
		if subtotal, err = domain.SumCents(subtotal, li.AmountCents); err != nil {
			return domain.Invoice{}, errs.Invalid("line_items", "the line items' total is too large")
		}
		items = append(items, li)
	}
	// An invoice that omits its billing window gets "now → now", so the NOT
	// NULL period columns have values.
	periodStart := input.BillingPeriodStart
	periodEnd := input.BillingPeriodEnd
	if periodStart.IsZero() {
		periodStart = now
	}
	if periodEnd.IsZero() {
		periodEnd = now
	}

	// One commit line and nothing else is a top-up (the store refuses a
	// commit line beside another line). A top-up (createTopup) gets no due
	// date, and issued_at only when paid.
	if len(items) == 1 && items[0].IsCommitLine() {
		return s.createTopup(ctx, tenantID, input, ts, billingLoc, periodStart, periodEnd, items[0])
	}

	// An operator's draft gets an issue and a due date now; Finalize replaces
	// both at issue (FinalizeInput). So on a voided invoice issued_at does
	// not say it was ever issued: bill_to_snapshot does (VoidedBeforeIssue).
	issuedAt := now
	// Net N runs on the tenant's civil calendar, so the due date stays the
	// same wall-clock time across a DST change.
	// The zone stamped on the invoice: its due date and its zone come from
	// the same settings read.
	dueAt := domain.AddDaysIn(now, netDays, billingLoc)

	inv := domain.Invoice{
		CustomerID:         input.CustomerID,
		BillingTimezone:    billingLoc.String(),
		Status:             domain.InvoiceDraft,
		PaymentStatus:      domain.PaymentPending,
		Currency:           currency,
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodEnd,
		IssuedAt:           &issuedAt,
		DueAt:              &dueAt,
		NetPaymentTermDays: netDays,
		// The operator types this invoice's amounts under the tenant's setting
		// now, so a later switch of the setting does not change them.
		TaxInclusive: ts.TaxInclusive,
		Memo:         strings.TrimSpace(input.Memo),
		// Operator-composed invoices are billing_reason='manual', mirroring
		// Stripe. Finalize computes tax at finalize-time for these (usage
		// invoices carry none).
		BillingReason: domain.BillingReasonManual,
	}

	// Take the number on the transaction that inserts the invoice. Invoice
	// numbers must run without a gap, and a create that fails then gives its
	// number back.
	number := func(tx *sql.Tx) (string, error) {
		return s.settings.NextInvoiceNumberTx(ctx, tx, tenantID)
	}

	// Tax is worked out at finalize (TaxInvoice), so until then the
	// totals equal the subtotal.
	inv.SubtotalCents = subtotal
	inv.TotalAmountCents = subtotal
	inv.AmountDueCents = subtotal
	return s.store.CreateWithLineItems(ctx, tenantID, inv, items, number, func(tx *sql.Tx, created domain.Invoice) error {
		return s.logCreated(ctx, tx, created, len(items))
	})
}

// createTopup creates a top-up: a draft that sells prepaid credit, frozen at
// create. It has no number (the payment issues and numbers it), no due date,
// and its hosted-page token, so it can be paid at once. The line keeps the
// tenant's credit validity as it is now, so a later change of the setting
// leaves this top-up as it was.
//
// Its tax is worked out here, before anything is stored, and the customer
// pays it: the line's price is before tax, and the usage the credit pays for
// carries none (ADR-078's 2026-12-09 amendment). When the tax provider
// cannot answer, the create is refused and nothing is stored (TaxTopup), so
// a top-up's tax is always settled. The tax_calculations row is linked to
// the top-up on the create's transaction, so the top-up's own calculation
// can be found later.
//
// Payment terms do not apply: nothing is owed until it is paid, so it is
// stored with none.
func (s *Service) createTopup(ctx context.Context, tenantID string, input CreateInput, ts domain.TenantSettings, billingLoc *time.Location, periodStart, periodEnd time.Time, line domain.InvoiceLineItem) (domain.Invoice, error) {
	line.CreditValidDays = ts.TopupCreditValidDays
	taxed, err := s.topupTaxer.TaxTopup(ctx, tenantID, input.CustomerID, line.Currency, line)
	if err != nil {
		return domain.Invoice{}, err
	}
	total, err := domain.AddCents(taxed.SubtotalCents, taxed.TaxAmountCents)
	if err != nil {
		return domain.Invoice{}, errs.Invalid("line_items", "the price with its tax is too large")
	}
	inv := domain.Invoice{
		CustomerID:         input.CustomerID,
		BillingTimezone:    billingLoc.String(),
		Status:             domain.InvoiceDraft,
		PaymentStatus:      domain.PaymentPending,
		Currency:           line.Currency,
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodEnd,
		Memo:               strings.TrimSpace(input.Memo),
		BillingReason:      domain.BillingReasonTopup,
		SubtotalCents:      taxed.SubtotalCents,
		TaxFacts:           taxed.TaxFacts,
		TotalAmountCents:   total,
		AmountDueCents:     total,
		CustomerStarted:    input.customerStarted,
	}
	return s.store.CreateWithLineItems(ctx, tenantID, inv, []domain.InvoiceLineItem{taxed.Line}, nil, func(tx *sql.Tx, created domain.Invoice) error {
		if err := s.store.LinkTaxCalculationTx(ctx, tx, created.ID, taxed.CalculationRecordID); err != nil {
			return err
		}
		return s.logCreated(ctx, tx, created, 1)
	})
}

// logCreated writes the audit row of an invoice an operator or API caller
// created, on the create's transaction (ADR-090). The engine's invoices get a
// finalize row instead (billing.finalizeAuditEntry).
//
// Do not rename the action, the resource or the metadata keys: the dashboard's
// audit log reads them.
func (s *Service) logCreated(ctx context.Context, tx *sql.Tx, created domain.Invoice, lineItemCount int) error {
	return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCreate,
		ResourceType:  "invoice",
		ResourceID:    created.ID,
		ResourceLabel: created.InvoiceNumber,
		Metadata: map[string]any{
			"customer_id":        created.CustomerID,
			"total_amount_cents": created.TotalAmountCents,
			"currency":           created.Currency,
			"line_item_count":    lineItemCount,
		},
	})
}

// LineItemInput is one line of a new invoice. Its amount is Quantity times
// UnitAmountCents.
type LineItemInput struct {
	Description     string `json:"description"`
	Quantity        int64  `json:"quantity"`
	UnitAmountCents int64  `json:"unit_amount_cents"`

	// CommitGrantedCents marks the line as a prepaid-commit purchase
	// (ADR-078). An invoice created with this line alone is a top-up: when
	// it is paid, a credit block of this many cents is granted (may differ
	// from the line price — discounted commits). It must be alone on its
	// invoice (checked in the store).
	CommitGrantedCents *int64 `json:"commit_granted_cents,omitempty"`
}

// buildLineItem checks one line of a new invoice and works out its amount.
// Every such line is an add_on line: usage and base fee lines are billing's,
// and the overview counts usage lines as usage billed.
func buildLineItem(input LineItemInput, currency string) (domain.InvoiceLineItem, error) {
	desc := strings.TrimSpace(input.Description)
	if desc == "" {
		return domain.InvoiceLineItem{}, errs.Required("description")
	}
	if input.Quantity <= 0 {
		return domain.InvoiceLineItem{}, errs.Invalid("quantity", "must be greater than 0")
	}
	if input.UnitAmountCents <= 0 {
		return domain.InvoiceLineItem{}, errs.Invalid("unit_amount_cents", "must be greater than 0")
	}

	amountCents := input.Quantity * input.UnitAmountCents
	// int64 overflow guard: quantity and unit price are individually
	// valid (> 0), but their product can wrap negative and PERSIST as a
	// negative line/total — a silently corrupted money document.
	// Quantity > 0 was enforced above, so the division is safe.
	if amountCents/input.Quantity != input.UnitAmountCents {
		return domain.InvoiceLineItem{}, errs.Invalid("amount", "quantity × unit_amount_cents overflows — split the charge across multiple line items")
	}

	// A line that buys credit (CommitGrantedCents set, ADR-078): its own
	// rules are checked here. The rules about its invoice (a top-up only,
	// and the line alone on it) are checked in the store, which every new
	// invoice goes through (CreateWithLineItemsTx).
	if input.CommitGrantedCents != nil {
		if *input.CommitGrantedCents <= 0 {
			return domain.InvoiceLineItem{}, errs.Invalid("commit_granted_cents", "must be greater than 0")
		}
		if *input.CommitGrantedCents > domain.MaxCreditGrantCents {
			return domain.InvoiceLineItem{}, errs.Invalid("commit_granted_cents", "cannot exceed 100000000 (1,000,000.00 in that currency)")
		}
	}

	return domain.InvoiceLineItem{
		LineType:           domain.LineTypeAddOn,
		Description:        desc,
		Quantity:           input.Quantity,
		UnitAmountCents:    input.UnitAmountCents,
		AmountCents:        amountCents,
		TotalAmountCents:   amountCents,
		Currency:           currency,
		CommitGrantedCents: input.CommitGrantedCents,
	}, nil
}
