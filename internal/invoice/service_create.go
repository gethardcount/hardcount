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

// ErrCurrencyUnavailable means that Create could not read the invoice's
// currency. The handler answers 503, and the client may try again.
var ErrCurrencyUnavailable = errors.New("could not read the customer's billing currency")

// resolveCurrency returns the currency of an invoice an operator makes
// (ADR-100, ADR-129). Without a requested one it takes the first that is set:
// the billing profile's, the plan's, the tenant's default.
//
// Either way the result must agree with the profile's and the plan's currency,
// when they have one. Credit pays only invoices in its own currency, so an
// invoice in another one would sell credit that the customer's invoices cannot
// use.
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

// requireCustomer checks that the customer is the tenant's, in this mode. The
// foreign key does not: it is not subject to row-level security, so the insert
// would accept another tenant's customer.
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
	// NetPaymentTermDays is the days until the invoice is due. nil takes the
	// tenant's terms; 0 means due on receipt.
	NetPaymentTermDays *int   `json:"net_payment_term_days,omitempty"`
	Memo               string `json:"memo,omitempty"`
	// LineItems are the invoice's lines, at least one. They never change after
	// the create.
	LineItems []LineItemInput `json:"line_items"`
	// customerStarted marks a top-up that the customer started from their cost
	// page (StartCustomerTopup). It is unexported so that no request body can
	// set it.
	customerStarted bool
}

// Create makes a draft invoice, or a top-up when its only line buys credit.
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

	// Store currencies in capitals, because reports compare them as they are.
	// Check a requested one before anything is read: a wrong code, or a
	// currency without cents, must not reach Stripe (ADR-100).
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))
	if currency != "" {
		if err := domain.ValidateCurrency(currency); err != nil {
			return domain.Invoice{}, err
		}
	}

	// Read the tenant's settings once: payment terms, zone, default currency
	// and tax. When that fails, refuse the create and guess none of them.
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		// Without a requested currency the default may be needed, so answer
		// that the currency cannot be read.
		if currency == "" {
			return domain.Invoice{}, fmt.Errorf("%w: read tenant settings: %v", ErrCurrencyUnavailable, err)
		}
		return domain.Invoice{}, fmt.Errorf("read tenant settings: %w", err)
	}
	currency, err = s.resolveCurrency(ctx, tenantID, input.CustomerID, currency, ts.DefaultCurrency)
	if err != nil {
		return domain.Invoice{}, err
	}
	// Keep the tenant's zone on the invoice (ADR-077), so its PDF, hosted page
	// and email show every date in the same zone as the dashboard.
	billingLoc := domain.LoadLocationOrUTC(ts.Timezone)

	// Take the requested terms, 0 included, and treat a negative number as 0.
	// Without any, take the tenant's.
	var netDays int
	if input.NetPaymentTermDays != nil {
		netDays = max(*input.NetPaymentTermDays, 0)
	} else {
		if ts.NetPaymentTerms < 0 {
			return domain.Invoice{}, fmt.Errorf("tenant net payment terms is negative (%d)", ts.NetPaymentTerms)
		}
		netDays = ts.NetPaymentTerms
	}

	now := s.clock.Now(ctx)

	// Build every line before the transaction opens. It holds the tenant's
	// number row until it commits, so it must do nothing but write.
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
	// Without a period use now for both ends, because the columns are NOT
	// NULL.
	periodStart := input.BillingPeriodStart
	periodEnd := input.BillingPeriodEnd
	if periodStart.IsZero() {
		periodStart = now
	}
	if periodEnd.IsZero() {
		periodEnd = now
	}

	// An invoice with one line that buys credit is a top-up.
	if len(items) == 1 && items[0].IsCommitLine() {
		return s.createTopup(ctx, tenantID, input, ts, billingLoc, periodStart, periodEnd, items[0])
	}

	// A draft gets an issue date and a due date now, and Finalize replaces
	// both. So issued_at on a voided invoice does not mean that it was issued;
	// bill_to_snapshot does (VoidedBeforeIssue).
	issuedAt := now
	// Count the days on the tenant's calendar, so that the due time stays the
	// same when the clocks change.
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
		// Keep the tax setting under which the operator typed the amounts, so
		// that a later change of it does not change them.
		TaxInclusive: ts.TaxInclusive,
		Memo:         strings.TrimSpace(input.Memo),
		// Finalize works out the tax of a manual invoice.
		BillingReason: domain.BillingReasonManual,
	}

	// Take the number in the transaction that inserts the invoice. Invoice
	// numbers must have no gaps, and a create that fails then gives its number
	// back.
	number := func(tx *sql.Tx) (string, error) {
		return s.settings.NextInvoiceNumberTx(ctx, tx, tenantID)
	}

	// Tax is worked out at finalize, so until then the total is the subtotal.
	inv.SubtotalCents = subtotal
	inv.TotalAmountCents = subtotal
	inv.AmountDueCents = subtotal
	return s.store.CreateWithLineItems(ctx, tenantID, inv, items, number, func(tx *sql.Tx, created domain.Invoice) error {
		return s.logCreated(ctx, tx, created, len(items))
	})
}

// createTopup makes a top-up: a draft that sells prepaid credit. It can be
// paid at once, so it gets its hosted page's token now. It has no number yet,
// because its payment issues it, and no due date or payment terms, because
// nothing is owed.
//
// The customer pays tax on the top-up, on top of the line's price, and none on
// the usage that the credit pays for (ADR-078). The tax is worked out before
// anything is stored. When that fails, the create is refused, so a stored
// top-up always has its tax.
//
// The line keeps the tenant's credit validity of today, so a later change of
// the setting does not change this top-up.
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

// logCreated writes the audit row for a new invoice, in the create's
// transaction (ADR-090). An invoice from the billing engine gets a finalize
// row instead (billing.finalizeAuditEntry).
//
// Do not rename the action, the resource or the metadata keys, because the
// dashboard's audit log reads them.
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

	// CommitGrantedCents makes the line buy prepaid credit (ADR-078). When the
	// invoice is paid, the customer gets this many cents of credit. It can
	// differ from the line's price, for a discount. Such a line must be the
	// only one on its invoice.
	CommitGrantedCents *int64 `json:"commit_granted_cents,omitempty"`
}

// buildLineItem checks one line of a new invoice and works out its amount. The
// line's type is always add_on. Usage and base fee lines come from billing,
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
	// Refuse a product that does not fit in an int64. It would wrap around and
	// be stored as a wrong amount. The quantity is above 0 here, so the
	// division is safe.
	if amountCents/input.Quantity != input.UnitAmountCents {
		return domain.InvoiceLineItem{}, errs.Invalid("amount", "quantity × unit_amount_cents overflows — split the charge across multiple line items")
	}

	// Check the line's own rules. The store checks that it is alone on its
	// invoice (CreateWithLineItemsTx).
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
