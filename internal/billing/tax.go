package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/tax"
)

// TaxProviderResolver returns the tax provider a tenant's settings name.
type TaxProviderResolver interface {
	Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error)
}

// TaxCalculationStore keeps each answer of a tax provider. *tax.PostgresStore
// implements it.
//
//   - Record saves one and returns the row's ID. invoiceID is empty for a
//     top-up, which is not stored yet.
//   - LookupCalculationUsableUntil returns when Stripe stops accepting a
//     calculation: its expires_at or, when the saved answer has none, 24 hours
//     after it was saved. It returns errs.ErrNotFound when there is no such
//     row.
type TaxCalculationStore interface {
	Record(ctx context.Context, tenantID, invoiceID string, req tax.Request, res *tax.Result) (string, error)
	LookupCalculationUsableUntil(ctx context.Context, tenantID, invoiceID, providerRef string) (time.Time, error)
}

// taxCalculationExpiryMargin is how long before a calculation expires
// CommitTax stops using it, so Stripe is not sent one it is about to refuse.
const taxCalculationExpiryMargin = time.Hour

// SetTaxProviderResolver sets where the tenant's tax provider comes from.
// Required.
func (e *Engine) SetTaxProviderResolver(r TaxProviderResolver) {
	e.taxProviders = r
}

// SetTaxCalculationStore sets where the providers' answers are kept. Required.
func (e *Engine) SetTaxCalculationStore(s TaxCalculationStore) {
	e.taxCalcStore = s
}

// CommitTax records a finalized invoice's tax at Stripe, and saves the ID of
// the tax transaction on the invoice, which a later credit note or void needs
// to reverse it. It uses Stripe even when the tenant has changed provider
// since (settingsForTaxDocument).
//
// An error does not mean nothing was recorded, because Stripe's answer can be
// lost. The invoice stands either way. A job tries again until the calculation
// expires (RetryPendingTaxCommit), and finds the transaction if there is one.
// When only saving the ID fails, that is logged and nil is returned; the same
// job saves it later.
func (e *Engine) CommitTax(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	// Put the tenant on ctx. The Stripe provider finds the tenant's keys by it,
	// and a background job's ctx has none.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, calculationID))
	if err != nil {
		return fmt.Errorf("resolve provider: %w", err)
	}
	if err := e.checkTaxCalculationUsable(ctx, tenantID, invoiceID, calculationID); err != nil {
		return err
	}
	committed, err := provider.Commit(ctx, calculationID, invoiceID)
	if err != nil {
		return err
	}
	if committed.TransactionID != "" {
		// Stripe has recorded the tax, so save the ID even when ctx has run
		// out of time.
		saveCtx, cancel := run.Record(ctx)
		defer cancel()
		if err := e.invoices.SetTaxTransaction(saveCtx, tenantID, invoiceID, committed.TransactionID, committed.Lines); err != nil {
			slog.WarnContext(ctx, "tax: commit succeeded but persisting tax_transaction_id failed",
				"error", err, "tenant_id", tenantID, "invoice_id", invoiceID,
				"tax_transaction_id", committed.TransactionID)
		}
	}
	return nil
}

// checkTaxCalculationUsable returns an error with the code
// tax_calculation_expired when Stripe no longer accepts the calculation, or
// soon will not (taxCalculationExpiryMargin).
//
// With no saved row the expiry is not known, so it returns nil and Stripe
// decides. A failed read is an error, so the commit is tried again later and
// not sent unchecked.
func (e *Engine) checkTaxCalculationUsable(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	if calculationID == "" {
		return nil
	}
	usableUntil, lookupErr := e.taxCalcStore.LookupCalculationUsableUntil(ctx, tenantID, invoiceID, calculationID)
	if lookupErr == nil {
		// Use the real time, not clock.Now(ctx): the calculation expires at
		// Stripe.
		if now := time.Now().UTC(); now.After(usableUntil.Add(-taxCalculationExpiryMargin)) { //nolint:forbidigo // wall-clock: the calculation expires at Stripe in real time, not at the action's bound instant
			de := errs.InvalidState(fmt.Sprintf(
				"tax calculation expired (usable until %s): Stripe no longer records its tax",
				usableUntil.UTC().Format(time.RFC3339)))
			// Give it a code, so a caller need not read the message.
			return de.WithCode("tax_calculation_expired")
		}
	} else if !errors.Is(lookupErr, errs.ErrNotFound) {
		return fmt.Errorf("tax expiry guard: look up calculation expiry: %w", lookupErr)
	}
	return nil
}

// ReverseTax reverses an invoice's recorded tax, all or a part, for a void or
// a credit note. It uses Stripe even when the tenant has changed provider
// since (settingsForTaxDocument). A request that names no transaction goes to
// the tenant's own provider; those that keep no record return an empty result.
func (e *Engine) ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	// Put the tenant on ctx. The Stripe provider finds the tenant's keys by it,
	// and a background job's ctx has none.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, req.OriginalTransactionID))
	if err != nil {
		return nil, fmt.Errorf("resolve provider: %w", err)
	}
	return provider.Reverse(ctx, req)
}

// settingsForTaxDocument returns ts with Stripe as the tax provider when
// upstreamRef is not empty. Only Stripe gives its calculations and
// transactions a reference, so a document that has one must be finished or
// reversed there, whatever the tenant uses today.
func settingsForTaxDocument(ts domain.TenantSettings, upstreamRef string) domain.TenantSettings {
	if upstreamRef != "" {
		ts.TaxProvider = "stripe_tax"
	}
	return ts
}

// TaxApplication is the tax of an invoice, as applyTax worked it out.
// SubtotalCents and DiscountCents are before tax and are what to save on the
// invoice: subtotal − discount + tax is what the customer pays. Buyer is the
// billing profile the tax was worked out from.
type TaxApplication struct {
	// TaxFacts is copied onto the invoice whole, so no field is forgotten.
	domain.TaxFacts
	SubtotalCents int64
	DiscountCents int64
	Buyer         domain.CustomerBillingProfile
	// CalculationRecordID is the row in tax_calculations with the provider's
	// answer. A top-up's row names no invoice until the top-up is created
	// (invoice.LinkTaxCalculationTx).
	CalculationRecordID string
}

// displayTaxRate returns the tax rate to show on the invoice: the rate its
// taxed lines share or, when they differ, effectiveRate, which is tax ÷
// subtotal. Lines without tax do not count.
//
// The shared rate is the legal one. Tax ÷ subtotal can be a little off,
// because the tax is rounded to cents: 8.88% for a rate of 8.875%. Only what
// is shown depends on this, never the amount (ADR-047).
func displayTaxRate(lines []tax.ResultLine, effectiveRate float64) float64 {
	rate := -1.0
	for _, l := range lines {
		if l.TaxAmountCents == 0 {
			continue
		}
		switch {
		case rate < 0:
			rate = l.TaxRate
		case math.Abs(l.TaxRate-rate) > 1e-9:
			return effectiveRate // genuinely mixed rates → blended effective
		}
	}
	if rate <= 0 {
		return effectiveRate // no taxed line carried a positive rate
	}
	return rate
}

// domesticReverseCharge reports whether a customer marked reverse_charge is in
// the seller's own country. That is probably a mistake: under reverse charge a
// business in another country pays the tax itself, and a buyer in the same
// country is taxed as usual. It returns false when either country is unknown.
//
// The seller may be registered in more countries than CompanyCountry, so this
// is a hint and not a rule (ADR-052).
func domesticReverseCharge(status domain.CustomerTaxStatus, customerCountry, registrationCountry string) bool {
	if status != domain.TaxStatusReverseCharge {
		return false
	}
	c := strings.TrimSpace(customerCountry)
	r := strings.TrimSpace(registrationCountry)
	if c == "" || r == "" {
		return false
	}
	return strings.EqualFold(c, r)
}

// loadTaxSettings puts the tenant on ctx and reads its settings. Do not read
// TaxInclusive from them: an invoice has its own (TaxInvoice), and a top-up's
// price never includes tax (TaxTopup).
func (e *Engine) loadTaxSettings(ctx context.Context, tenantID string) (context.Context, domain.TenantSettings, error) {
	// Put the tenant on ctx. The Stripe provider finds the tenant's keys by
	// it, and a background job's ctx has none.
	ctx = auth.WithTenantID(ctx, tenantID)

	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("load tenant settings: %w", err)
	}
	return ctx, ts, nil
}

// applyTax works out the tax on lineItems and writes it on them. ctx must
// carry the tenant (loadTaxSettings). inclusive says whether these prices
// include tax; do not use ts.TaxInclusive for it.
//
// It sends the lines, their tax codes and the customer's billing profile to
// the tenant's tax provider. When prices include tax, each line's amount
// becomes the amount before tax. The answer is saved in tax_calculations under
// invoiceID, which is empty for a top-up.
//
// When the provider fails, it returns that refusal (taxRefusal), and the
// caller must store nothing. Never charge zero tax instead (ADR-041).
func (e *Engine) applyTax(ctx context.Context, ts domain.TenantSettings, inclusive bool, tenantID, invoiceID, customerID, currency string, subtotal int64, lineItems []domain.InvoiceLineItem) (TaxApplication, error) {
	// Check that the amounts fit first, so no sum below can overflow. Every
	// taxed invoice passes here.
	if err := checkLineAmountsFit(lineItems); err != nil {
		return TaxApplication{}, err
	}
	subtotal, err := commitInvoiceSubtotal(lineItems, subtotal)
	if err != nil {
		return TaxApplication{}, err
	}
	app := TaxApplication{
		SubtotalCents: subtotal,
		TaxFacts:      domain.TaxFacts{TaxName: ts.TaxName},
	}

	// A provider that is not set up, or not known, is an error here. Falling
	// back to another would put a wrong tax on the invoice (ADR-041).
	provider, err := e.taxProviders.Resolve(ctx, ts)
	if err != nil {
		return TaxApplication{}, errs.Unavailable("tax_provider_not_configured",
			"The tax provider in settings can't be used. Choose one that is set up, then try again.", err)
	}
	app.TaxProvider = provider.Name()

	var profile domain.CustomerBillingProfile
	if customerID != "" {
		bp, err := e.profiles.GetBillingProfile(ctx, tenantID, customerID)
		switch {
		case err == nil:
			profile = bp
			app.TaxCountry = bp.Country
			app.TaxID = bp.TaxID
			app.Buyer = bp
		case errors.Is(err, errs.ErrNotFound):
			// No billing profile: work out the tax without one.
		default:
			// Any other error fails the tax. Without the profile, the
			// customer's exemption, reverse charge, address and tax ID would
			// be ignored.
			return TaxApplication{}, fmt.Errorf("get billing profile for tax: %w", err)
		}
	}

	// Warn when a reverse_charge customer is in the seller's own country
	// (domesticReverseCharge): the invoice has no tax, and probably should
	// have some. It is not refused, because the operator set that status, and
	// with the manual and none providers it is the only way to use reverse
	// charge.
	if domesticReverseCharge(profile.TaxStatus, profile.Country, ts.CompanyCountry) {
		slog.WarnContext(ctx, "tax: domestic reverse charge — buyer is in the seller's registration country, so reverse charge does not apply; invoice zero-rated on the operator's explicit override. Verify this customer's tax status (reverse charge is cross-border B2B only).",
			"tenant_id", tenantID, "customer_id", customerID,
			"customer_country", profile.Country, "registration_country", ts.CompanyCountry)
	}

	reqLines, err := taxRequestLines(lineItems)
	if err != nil {
		return TaxApplication{}, err
	}

	req := tax.Request{
		Currency: currency,
		CustomerAddress: tax.Address{
			Line1:      profile.AddressLine1,
			Line2:      profile.AddressLine2,
			City:       profile.City,
			State:      profile.State,
			PostalCode: profile.PostalCode,
			Country:    profile.Country,
		},
		CustomerTaxID:        profile.TaxID,
		CustomerTaxIDType:    profile.TaxIDType,
		CustomerStatus:       profile.TaxStatus,
		CustomerExemptReason: profile.TaxExemptReason,
		TaxInclusive:         inclusive,
		DefaultTaxCode:       ts.DefaultProductTaxCode,
		LineItems:            reqLines,
	}

	res, err := provider.Calculate(ctx, req)
	if err != nil {
		return TaxApplication{}, taxRefusal(err)
	}

	app.TaxAmountCents = res.TotalTaxCents
	app.TaxRate = displayTaxRate(res.Lines, res.EffectiveRate)
	if res.TaxName != "" {
		app.TaxName = res.TaxName
	}
	if res.TaxCountry != "" {
		app.TaxCountry = res.TaxCountry
	}
	app.TaxCalculationID = res.CalculationID
	app.TaxReverseCharge = res.ReverseCharge
	app.TaxExemptReason = res.ExemptReason

	// Write each result on its line, by position. A line without a result, or
	// whose result has no Ref, stays as it is.
	var netSubtotalSum int64
	for i := range lineItems {
		if i >= len(res.Lines) {
			break
		}
		rl := res.Lines[i]
		if rl.Ref == "" {
			continue
		}
		net := rl.NetAmountCents
		lineItems[i].AmountCents = net
		lineItems[i].TaxRate = rl.TaxRate
		lineItems[i].TaxAmountCents = rl.TaxAmountCents
		lineItems[i].TaxJurisdiction = rl.Jurisdiction
		lineItems[i].TaxCode = rl.TaxCode
		lineItems[i].TaxabilityReason = rl.TaxabilityReason
		total, ok := addCentsSigned(net, rl.TaxAmountCents)
		if !ok {
			return TaxApplication{}, fmt.Errorf("line %d total with tax: %w", i, domain.ErrAmountOverflow)
		}
		lineItems[i].TotalAmountCents = total
		if netSubtotalSum, err = addCents(netSubtotalSum, net); err != nil {
			return TaxApplication{}, fmt.Errorf("invoice net subtotal: %w", err)
		}
	}

	// Prices include tax, so the lines now hold less than the price. Save
	// their sum as the subtotal.
	if inclusive && netSubtotalSum != subtotal {
		app.SubtotalCents = netSubtotalSum
		// Set the discount so that the total is still the price the customer
		// was shown. It is 0 unless the provider's line taxes do not add up to
		// its total. It is never below 0, and the total is then a little less
		// than the price.
		netWithTax, err := addCents(netSubtotalSum, res.TotalTaxCents)
		if err != nil {
			return TaxApplication{}, fmt.Errorf("invoice net with tax: %w", err)
		}
		netDiscount, err := subCents(netWithTax, subtotal)
		if err != nil {
			return TaxApplication{}, fmt.Errorf("invoice discount: %w", err)
		}
		app.DiscountCents = max(netDiscount, 0)
	}
	// Check the total too, because callers add it up without a check. Refuse
	// one below zero. Every line is zero or more, so only a wrong answer from
	// a provider gives one.
	net, ok := addCentsSigned(app.SubtotalCents, -app.DiscountCents)
	if !ok {
		return TaxApplication{}, fmt.Errorf("invoice total: %w", domain.ErrAmountOverflow)
	}
	total, ok := addCentsSigned(net, app.TaxAmountCents)
	if !ok {
		return TaxApplication{}, fmt.Errorf("invoice total with tax: %w", domain.ErrAmountOverflow)
	}
	if total < 0 {
		return TaxApplication{}, fmt.Errorf("%w: %d cents (subtotal %d - discount %d + tax %d from %s)",
			errTotalBelowZero, total, app.SubtotalCents, app.DiscountCents, app.TaxAmountCents, app.TaxProvider)
	}

	recordID, err := e.taxCalcStore.Record(ctx, tenantID, invoiceID, req, res)
	if err != nil {
		// Fail when the answer cannot be saved. checkTaxCalculationUsable
		// needs its expiry, and lets a calculation without a row through.
		return TaxApplication{}, fmt.Errorf("persist tax calculation %q: %w", res.CalculationID, err)
	}
	app.CalculationRecordID = recordID

	return app, nil
}

// taxRefusal is the API's answer when the provider could not work out the tax,
// in the provider's words. Its code is "tax_" and the kind of failure
// (tax.Classify):
//
//   - 422 when the customer's details or address must be fixed;
//   - 503 otherwise, such as an outage: the same request can be sent again.
func taxRefusal(err error) error {
	class := tax.Classify(err)
	code := "tax_" + string(class)
	// The message adds its own full stop.
	msg := strings.TrimRight(tax.FailureText(err), ". ")
	switch class {
	case tax.ErrCodeCustomerDataInvalid:
		return errs.Invalid("customer", "The tax provider can't tax this customer: "+msg+
			". Fix the customer's billing details, then try again.").WithCode(code)
	case tax.ErrCodeJurisdictionUnsupported:
		return errs.Invalid("customer", "The tax provider can't tax this customer's location: "+msg+
			". Add a tax registration for it in Stripe, or fix the customer's address, then try again.").WithCode(code)
	case tax.ErrCodeProviderAuth:
		return errs.Unavailable(code, "The tax provider refused the account's key: "+msg+
			". Update the Stripe key in Settings, then try again.", err)
	case tax.ErrCodeProviderNotConfigured:
		return errs.Unavailable(code, "Taxes are set to Stripe Tax, and Stripe is not connected in this mode. "+
			"Connect it in Settings, or choose another tax provider, which changes both test and live, then try again.", err)
	}
	return errs.Unavailable(code, "The tax provider could not work out the tax: "+msg+". Try again.", err)
}

// taxFailure returns the API's answer to an error of applyTax: the error
// itself when it has a status and a code, else a 503 tax_unavailable.
func taxFailure(err error) error {
	if _, ok := errors.AsType[*errs.DomainError](err); ok {
		return err
	}
	return errs.Unavailable("tax_unavailable", "Could not work out the tax. Try again.", err)
}

// TaxTopup works out the tax of a top-up before it is stored. Its price never
// includes tax (ADR-078). It returns the line with its tax, the subtotal and
// tax to save, and the tax_calculations row to link to the new invoice.
//
// When the tax cannot be worked out, it returns the refusal (taxFailure) and
// nothing is stored, so no customer pays a top-up whose tax is unknown.
func (e *Engine) TaxTopup(ctx context.Context, tenantID, customerID, currency string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	ctx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return domain.TopupTax{}, errs.Unavailable("tax_unavailable", "Could not read the account's tax settings. Try again.", err)
	}
	lines := []domain.InvoiceLineItem{line}
	app, err := e.applyTax(ctx, ts, false, tenantID, "", customerID, currency, line.AmountCents, lines)
	if err != nil {
		return domain.TopupTax{}, taxFailure(err)
	}
	return domain.TopupTax{
		Line:                lines[0],
		SubtotalCents:       app.SubtotalCents,
		TaxFacts:            app.TaxFacts,
		CalculationRecordID: app.CalculationRecordID,
	}, nil
}

// errTotalBelowZero means the provider's answer makes the invoice's total
// negative.
var errTotalBelowZero = errors.New("the total with tax is below zero")

// TaxInvoice works out the tax of an operator's draft, inv with its lines,
// from the prices that were entered (storedTaxBasis). It uses the invoice's
// own TaxInclusive, not the tenant's setting now.
//
// It saves the provider's answer and leaves the invoice alone. The finalize
// that asked for the tax writes it, in the transaction that issues the
// invoice. Until then a draft has no tax.
//
// Call it with no transaction open, because the provider can take seconds. An
// error is the provider's refusal (taxRefusal) or a 503.
func (e *Engine) TaxInvoice(ctx context.Context, tenantID string, inv domain.Invoice, lines []domain.InvoiceLineItem) (domain.InvoiceTax, error) {
	ctx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return domain.InvoiceTax{}, taxFailure(err)
	}
	basis, subtotal, err := storedTaxBasis(inv, lines)
	if err != nil {
		return domain.InvoiceTax{}, taxFailure(err)
	}
	app, err := e.applyTax(ctx, ts, inv.TaxInclusive, tenantID, inv.ID, inv.CustomerID, inv.Currency, subtotal, basis)
	if err != nil {
		return domain.InvoiceTax{}, taxFailure(err)
	}
	keepEnteredAmounts(basis, lines)
	return domain.InvoiceTax{
		TaxFacts:      app.TaxFacts,
		SubtotalCents: app.SubtotalCents,
		DiscountCents: app.DiscountCents,
		// applyTax checked that this fits and is not negative.
		TotalAmountCents: app.SubtotalCents - app.DiscountCents + app.TaxAmountCents,
		Lines:            basis,
		Buyer:            app.Buyer,
	}, nil
}
