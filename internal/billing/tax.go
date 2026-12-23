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

// TaxProviderResolver returns the Provider implementation for a given
// tenant's settings. Injected into the engine so billing doesn't need to
// know about Stripe keys or the tenant's provider choice directly.
type TaxProviderResolver interface {
	Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error)
}

// TaxCalculationWriter persists a provider calculation to the
// tax_calculations audit table. Separate interface so engine tests can
// skip persistence without wiring a full postgres store.
//
// LookupCalculationUsableUntil powers the CommitTax expiry guard. A Stripe
// Tax calculation expires 90 days after it is made (the expires_at Stripe
// returns with it), and Stripe refuses to commit it after that. A commit
// still failing by then leaves the invoice with tax_calculation_id but no
// tax_transaction_id, so Stripe Tax reporting misses it. Returning the
// calculation's expiry lets CommitTax fail with tax_calculation_expired
// before it sends Stripe a calculation Stripe would refuse. Returns
// errs.ErrNotFound when no row matches; the caller skips the check. Manual
// and none results have no calculation id, so they are never looked up.
type TaxCalculationWriter interface {
	Record(ctx context.Context, tenantID, invoiceID string, req tax.Request, res *tax.Result) (string, error)
	LookupCalculationUsableUntil(ctx context.Context, tenantID, invoiceID, providerRef string) (time.Time, error)
}

// taxCalculationExpiryMargin is how long before a calculation's expiry the
// commit guard stops using it, so one about to expire isn't sent to Stripe
// just to bounce. The expiry itself is the calculation's own: Stripe Tax's
// expires_at, 90 days after it was made (tax.CalculationUsableUntilSQL).
const taxCalculationExpiryMargin = time.Hour

// SetTaxProviderResolver wires the per-tenant tax provider resolver. It is
// required: MustValidate refuses to boot without it. Without it a new
// invoice's tax fails (loadTaxSettings) rather than bill zero tax.
func (e *Engine) SetTaxProviderResolver(r TaxProviderResolver) {
	e.taxProviders = r
}

// SetTaxCalculationStore wires the writer of tax_calculations rows. It is
// required: MustValidate refuses to boot without it, and the expiry check
// (CheckTaxCalculationUsable) reads its rows.
func (e *Engine) SetTaxCalculationStore(s TaxCalculationWriter) {
	e.taxCalcStore = s
}

// CommitTax commits the named calculation to a tax_transaction, at the
// provider that made it: a calculation id is a Stripe Tax reference, so the
// commit goes to Stripe Tax whatever provider the tenant has selected since
// (settingsForTaxDocument). Used after invoice finalize to finalize Stripe Tax
// reporting. Returns nil when no resolver or settings reader is wired; an
// error when the tenant's settings can't be loaded or the commit fails. The invoice still
// exists either way, so the caller logs and does not unwind.
//
// On success, the returned upstream transaction id (Stripe: tx_xxx) is
// persisted onto the invoice so a later credit note can issue a tax
// reversal against it. Persistence failures are logged but non-fatal —
// the tax is still committed upstream and the calculation row + Stripe
// dashboard let an operator reconcile manually.
func (e *Engine) CommitTax(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	if e.taxProviders == nil || e.settings == nil {
		return nil
	}
	// Put the tenant on ctx: the Stripe Tax provider finds the tenant's Stripe
	// keys by auth.TenantID(ctx), which a background worker's ctx lacks.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, calculationID))
	if err != nil {
		return fmt.Errorf("resolve provider: %w", err)
	}
	if provider == nil {
		return nil
	}
	// Refuses an expired calculation before Stripe does.
	if err := e.CheckTaxCalculationUsable(ctx, tenantID, invoiceID, calculationID); err != nil {
		return err
	}
	committed, err := provider.Commit(ctx, calculationID, invoiceID)
	if err != nil {
		return err
	}
	if committed.TransactionID != "" {
		// Stripe has committed: save its id also when the row's time is used up.
		saveCtx, cancel := run.Record(ctx)
		defer cancel()
		if err := e.invoices.SetTaxTransaction(saveCtx, tenantID, invoiceID, committed.TransactionID, committed.Lines); err != nil {
			slog.Warn("tax: commit succeeded but persisting tax_transaction_id failed",
				"error", err, "tenant_id", tenantID, "invoice_id", invoiceID,
				"tax_transaction_id", committed.TransactionID)
		}
	}
	return nil
}

// CheckTaxCalculationUsable returns an error when the invoice's Stripe Tax
// calculation can no longer be committed. A calculation is valid until its
// expires_at, 90 days after it was made; the check stops
// taxCalculationExpiryMargin before that. Stripe refuses to commit an
// expired calculation ("calculation expired"). That error has code
// tax_calculation_expired.
//
// CommitTax runs it, so an expired calculation is never sent to Stripe. No
// finalize needs it: an operator's invoice gets a fresh calculation at
// finalize (TaxInvoice), and a usage invoice carries none.
//
// Returns nil when there is nothing to check: the store, resolver or settings
// reader is not wired, there is no calculation, or no tax_calculations row
// matches it. A failed read is an error, so the commit is tried again later
// rather than sent on an unreadable check.
func (e *Engine) CheckTaxCalculationUsable(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	if e.taxCalcStore == nil || calculationID == "" || e.taxProviders == nil || e.settings == nil {
		return nil
	}
	ctx = auth.WithTenantID(ctx, tenantID)
	// Resolve the tenant's selected provider. The expiry check applies
	// whatever provider is selected, because the calculation is Stripe Tax's.
	// The resolver never returns a nil provider, so the nil check below only
	// serves a stub resolver in tests.
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("tax expiry guard: read settings: %w", err)
	}
	provider, perr := e.taxProviders.Resolve(ctx, ts)
	if perr != nil {
		return fmt.Errorf("tax expiry guard: resolve provider: %w", perr)
	}
	if provider == nil {
		return nil
	}
	usableUntil, lookupErr := e.taxCalcStore.LookupCalculationUsableUntil(ctx, tenantID, invoiceID, calculationID)
	if lookupErr == nil {
		// The machine's time, not clock.Now(ctx): the calculation expires at
		// Stripe in real time, and usableUntil is Stripe's own instant.
		if now := time.Now().UTC(); now.After(usableUntil.Add(-taxCalculationExpiryMargin)) { //nolint:forbidigo // wall-clock: the calculation expires at Stripe in real time, not at the action's bound instant
			de := errs.InvalidState(fmt.Sprintf(
				"tax calculation expired (usable until %s): Stripe no longer records its tax",
				usableUntil.UTC().Format(time.RFC3339)))
			// A stable code, so a reader of the error need not parse the
			// message.
			return de.WithCode("tax_calculation_expired")
		}
	} else if !errors.Is(lookupErr, errs.ErrNotFound) {
		return fmt.Errorf("tax expiry guard: look up calculation expiry: %w", lookupErr)
	}
	return nil
}

// ReverseTax issues a reversal against a previously committed
// tax_transaction, at the provider that made it: a transaction id is a Stripe
// Tax reference, so the reversal goes to Stripe Tax whatever provider the
// tenant has selected since (settingsForTaxDocument). Called from the void
// path, the credit note issue path and their sweeps. Stripe Tax answers a
// reversal with a transaction id or an error, for a zero-tax transaction too
// (checked in test mode, 2026-11-10). An empty ReversalResult comes back only
// when no resolver is wired or the request names no transaction; a caller
// that holds a committed transaction treats it as a failure.
func (e *Engine) ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	if e.taxProviders == nil || e.settings == nil {
		return &tax.ReversalResult{}, nil
	}
	// Put the tenant on ctx: the Stripe Tax provider finds the tenant's Stripe
	// keys by auth.TenantID(ctx), which a background worker's ctx lacks.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, req.OriginalTransactionID))
	if err != nil {
		return nil, fmt.Errorf("resolve provider: %w", err)
	}
	if provider == nil {
		return &tax.ReversalResult{}, nil
	}
	return provider.Reverse(ctx, req)
}

// settingsForTaxDocument makes a commit or a reversal go to the provider that
// made the document, not the one the tenant has selected today. upstreamRef is
// the document's Stripe Tax reference: the calculation to commit, or the
// transaction to reverse. Only Stripe Tax has upstream state (the manual and
// none providers return no reference), so a non-empty one means the document
// is Stripe Tax's, and it is committed and reversed there.
func settingsForTaxDocument(ts domain.TenantSettings, upstreamRef string) domain.TenantSettings {
	if upstreamRef != "" {
		ts.TaxProvider = "stripe_tax"
	}
	return ts
}

// TaxApplication is the invoice-level tax summary returned by
// applyTax. The line items passed in are mutated in place with
// per-line TaxRate, TaxAmountCents, Jurisdiction, TaxCode, and
// TotalAmountCents so caller-side sums reconcile to TaxAmountCents.
//
// SubtotalCents and DiscountCents are the net (ex-tax) values the caller
// should persist to invoice.SubtotalCents / invoice.DiscountCents. In
// tax-exclusive mode they are the caller's subtotal and 0. In tax-inclusive
// mode the provider carves tax out of the gross line amounts and the engine
// rewrites lineItems[i].AmountCents to the net value so the invariant
// SubtotalCents - DiscountCents + TaxAmountCents = customer payment holds.
//
// TaxProvider / TaxCalculationID / TaxReverseCharge / TaxExemptReason are
// the durable audit snapshot stamped onto the invoice header.
//
// Buyer is the billing profile the tax was worked out from.
type TaxApplication struct {
	// TaxFacts: the shared calculation bundle (see
	// domain/tax_facts.go) — writers copy it onto invoices as ONE struct
	// assignment instead of hand-mirrored fields.
	domain.TaxFacts
	SubtotalCents int64
	DiscountCents int64
	Buyer         domain.CustomerBillingProfile
	// CalculationRecordID is the tax_calculations row the provider's answer
	// was written to; empty when none was written. A finalize's row names its
	// invoice. A top-up's names none until the top-up's create links it
	// (invoice.LinkTaxCalculationTx).
	CalculationRecordID string
}

// displayTaxRate picks the rate to persist as invoice-level invoices.tax_rate.
// When every taxed line shares one rate (the common single-jurisdiction case)
// that statutory rate is authoritative — it is the real rate the customer was
// charged and what an auditor expects to read on the invoice. Only when lines
// carry genuinely different rates (a multi-jurisdiction invoice, where no
// single statutory rate exists) do we fall back to the blended effective rate
// (tax ÷ subtotal). Untaxed/exempt lines (TaxAmountCents == 0) are skipped so
// a mix of taxed + exempt lines still counts as single-rate.
//
// This unifies stripe_tax with the manual provider, which already reports its
// configured statutory rate as the effective rate. Stripe computes effective
// as tax÷subtotal, so a $100 NYC invoice would otherwise store 8.88 (888÷10000)
// instead of the 8.8750 its line items carry — a display/audit defect, never a
// mischarge (the amount is always Stripe's verbatim figure). See ADR-047.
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

// domesticReverseCharge reports whether a reverse_charge customer sits in the
// seller's own registration country — a likely-wrong override, since reverse
// charge applies only to CROSS-BORDER B2B (the buyer self-accounts in their own
// country; a buyer in the seller's country is taxed normally). Returns false
// when the status isn't reverse_charge or when either country is unknown (can't
// judge). Case- and whitespace-insensitive. CompanyCountry is a single-
// registration proxy (ADR-052), so this is a best-effort home-country signal,
// not full multi-registration enforcement.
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

// loadTaxSettings checks the tax wiring, puts the tenant on ctx and reads
// the tenant's settings: the provider and the tax name. Whether prices
// include tax is never read from them: a stored invoice's own TaxInclusive
// decides its terms (TaxInvoice), and a top-up is always before tax (TaxTopup).
func (e *Engine) loadTaxSettings(ctx context.Context, tenantID string) (context.Context, domain.TenantSettings, error) {
	// Wiring is required, not optional. Tests that don't need tax
	// must wire NoneProvider explicitly (e.NewResolver(nil) +
	// e.SetTaxProviderResolver) — the previous silent zero-tax
	// fallback masked misconfiguration in production. Fail loudly
	// here so the caller sees the misconfiguration in the log
	// instead of getting a $0-tax invoice.
	if e.taxProviders == nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("tax provider resolver not wired (call SetTaxProviderResolver)")
	}
	if e.settings == nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("settings store not wired")
	}

	// Put tenant_id on ctx before resolving the provider. The
	// StripeTaxProvider's clientForCtx reads auth.TenantID(ctx) to find the
	// tenant's Stripe keys, and a background worker's ctx (the scheduler
	// tick) has no tenant. Without it a worker's tax call finds no Stripe
	// client even when the keys exist.
	// A request's ctx already carries the tenant (the auth middleware).
	ctx = auth.WithTenantID(ctx, tenantID)

	// SettingsStore.Get synthesizes Hardcount defaults on miss
	// (tenant.DefaultSettings) — this Get returns a real error
	// only on a true DB failure, never on missing-row. Bootstrap
	// always creates the settings row, so missing-row is itself
	// rare.
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("load tenant settings: %w", err)
	}
	return ctx, ts, nil
}

// applyTax works out the tax on lineItems and stamps it on them, after the
// settings read: ctx carries the tenant, and ts is the tenant's settings.
// inclusive is whether these prices include tax: a stored invoice's own
// TaxInclusive, or false for a top-up. The provider request and the net-sum
// check read it, never ts.TaxInclusive. It serves an operator's invoice at
// finalize (TaxInvoice) and a top-up (TaxTopup).
//
// Flow:
//  1. Load the customer billing profile.
//  2. Resolve the Provider (NoneProvider / ManualProvider / StripeTaxProvider).
//  3. Build a tax.Request from the line items, billing profile, and plan-level
//     tax codes collected by the caller via InvoiceLineItem.TaxCode.
//  4. Call Provider.Calculate. When it fails, return the refusal (taxRefusal):
//     the caller stores nothing, and never charges zero tax instead (ADR-041).
//  5. Mutate line items in place with the per-line results. In inclusive
//     mode the provider returns carved net amounts; the engine rewrites
//     AmountCents to that net value so Subtotal - Discount + Tax == gross.
//  6. Write the calculation to tax_calculations as invoiceID's row (empty
//     for a top-up, which is not stored yet).
//
// A zero subtotal is taxed like any other: the provider is called and each
// line it returns is stamped.
func (e *Engine) applyTax(ctx context.Context, ts domain.TenantSettings, inclusive bool, tenantID, invoiceID, customerID, currency string, subtotal int64, lineItems []domain.InvoiceLineItem) (TaxApplication, error) {
	// Every taxed invoice passes here, so this is where its amounts are held
	// to int64 cents: when the lines' sizes sum inside
	// int64, no sum of them wraps, whatever the caller or the steps below
	// add up. (The callers' own sums are checked too.)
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

	// The resolver fails loud (ADR-041): tax_provider=stripe_tax with no
	// wired client, or an unrecognized provider string, returns an error
	// rather than silently substituting manual/none. The finalize or the
	// top-up is refused with it, so no invoice has a wrong tax.
	provider, err := e.taxProviders.Resolve(ctx, ts)
	if err != nil {
		return TaxApplication{}, errs.Unavailable("tax_provider_not_configured",
			"The tax provider in settings can't be used. Choose one that is set up, then try again.", err)
	}
	app.TaxProvider = provider.Name()

	var profile domain.CustomerBillingProfile
	if e.profiles != nil && customerID != "" {
		bp, err := e.profiles.GetBillingProfile(ctx, tenantID, customerID)
		switch {
		case err == nil:
			profile = bp
			app.TaxCountry = bp.Country
			app.TaxID = bp.TaxID
			app.Buyer = bp
		case errors.Is(err, errs.ErrNotFound):
			// No billing profile: calculate tax with an empty profile.
		default:
			// Any other read error fails the tax. An empty profile would
			// compute and commit tax without the customer's exemption,
			// reverse-charge status, address and tax ID.
			return TaxApplication{}, fmt.Errorf("get billing profile for tax: %w", err)
		}
	}

	// Log a warning, without blocking, when a reverse_charge customer is in
	// the seller's own registration country. Reverse charge applies only to
	// cross-border B2B; a buyer in the seller's country is taxed normally.
	//   - Not blocked: the operator's explicit status is honored, like an
	//     exempt status. On the manual and none providers it is the only way
	//     to reverse-charge.
	//   - Logged: the status zero-rates a sale that should be taxed.
	// For a standard customer the tax engine makes the cross-border decision
	// (Stripe applies reverse charge from the tax ID and the jurisdictions;
	// ADR-052). No-op when either country is unknown. CompanyCountry stands in
	// for a single registration country, so this is a best-effort check.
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

	// Apply per-line results, by position (taxRequestLines). A line the
	// provider returned no result for, or one with an empty Ref, is left
	// untouched.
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

	// Inclusive mode: the provider returned net line amounts; rewrite
	// subtotal/discount to net units so the invoice invariant holds.
	if inclusive && netSubtotalSum != subtotal {
		app.SubtotalCents = netSubtotalSum
		// Set the discount to netSubtotalSum + tax - subtotal, so the total
		// (netSubtotalSum - discount + tax) equals the gross subtotal the
		// customer pays. It is 0 when the provider's line taxes add up to its
		// total, as the manual provider's do. A negative result is clamped
		// to 0, and the total is then below the gross.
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
	// The invoice total (subtotal − discount + tax) must fit too; callers
	// work it out unchecked from these three. It is refused below zero, and
	// no row is written for it: every line is zero or above
	// (taxRequestLines), so only a provider's net or tax below zero gives
	// one. The none and manual providers never return one.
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

	if e.taxCalcStore != nil {
		recordID, err := e.taxCalcStore.Record(ctx, tenantID, invoiceID, req, res)
		if err != nil {
			// Fail when the row cannot be written. CheckTaxCalculationUsable
			// reads the calculation's expiry from it before the commit, and
			// lets a calculation with no row through.
			return TaxApplication{}, fmt.Errorf("persist tax calculation %q: %w", res.CalculationID, err)
		}
		app.CalculationRecordID = recordID
	}

	return app, nil
}

// taxRefusal is what a finalize or a credit purchase answers when the provider
// could not work out the tax, in the provider's own words. The code is tax_
// and the failure's class (tax.Classify):
//   - 422 when the provider refused the customer's details or where they
//     are, so fixing the customer is the way on;
//   - 503 otherwise (an outage, the provider's keys), so the same request
//     can be sent again.
func taxRefusal(err error) error {
	class := tax.Classify(err)
	code := "tax_" + string(class)
	// The sentence around the provider's words adds the full stop.
	msg := strings.TrimRight(errs.Clip(tax.CleanMessage(err.Error()), 500), ". ")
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

// taxFailure turns an applyTax error into the API's answer. An error that
// already has a status and a code is returned as it is. Any other becomes a
// 503 tax_unavailable.
func taxFailure(err error) error {
	if _, ok := errors.AsType[*errs.DomainError](err); ok {
		return err
	}
	return errs.Unavailable("tax_unavailable", "Could not work out the tax. Try again.", err)
}

// TaxTopup prices a top-up's one line before the top-up is stored. The
// provider taxes the line's price, never as tax-included: a top-up's price
// is always before tax (ADR-078's 2026-12-09 amendment). It returns the line
// with its tax, the top-up's subtotal and tax facts, and the tax_calculations
// row to link to the new invoice.
//
// When the provider cannot work out the tax, it returns the provider's
// refusal (taxRefusal: a 422 or a 503) and stores nothing, so no top-up is
// ever stored, or paid, with its tax unknown. Any other failure is a 503
// unless it carries its own status, and the same request can be sent again.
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

// errTotalBelowZero is the cause applyTax gives when the provider's answer
// makes the total below zero.
var errTotalBelowZero = errors.New("the total with tax is below zero")

// TaxInvoice works out the tax of an operator's draft (inv, with its lines).
// It saves the provider's answer in tax_calculations and changes nothing on
// the invoice: the finalize that asked for it writes the tax in the
// transaction that issues the invoice (invoice.PostgresStore.Finalize). A
// draft carries no tax before that, as at Stripe.
//
// The provider can take seconds, so this runs with no transaction open.
//
// The tax is worked out from the line prices (storedTaxBasis) and in the terms
// the invoice was priced in, not the tenant's setting now. A failure is the
// provider's refusal (taxRefusal), or a 503.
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
		// applyTax checked that this sum fits and is not below zero.
		TotalAmountCents: app.SubtotalCents - app.DiscountCents + app.TaxAmountCents,
		Lines:            basis,
		Buyer:            app.Buyer,
	}, nil
}
