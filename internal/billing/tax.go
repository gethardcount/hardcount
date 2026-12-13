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
	"github.com/gethardcount/hardcount/internal/platform/clock"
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
// LookupCalculationUsableUntil powers the CommitTax expiry guard.
// A Stripe Tax calculation expires (90 days after it is made, the
// expires_at Stripe returns with it) — an operator-finalized draft held
// longer than that fails at commit time and leaves the invoice with
// tax_calculation_id but no tax_transaction_id (i.e. Stripe Tax reporting
// silently broken). Returning the calc's expiry lets CommitTax fail loud
// before calling Stripe so the operator knows to retry tax first. Returns
// errs.ErrNotFound when no row matches; the caller skips the check. Manual
// and none results have no calculation id, so they are never looked up.
type TaxCalculationWriter interface {
	Record(ctx context.Context, tenantID, invoiceID string, req tax.Request, res *tax.Result) (string, error)
	LookupCalculationUsableUntil(ctx context.Context, tenantID, invoiceID, providerRef string) (time.Time, error)
	// LinkInvoice backfills invoice_id on the audit row once the invoice
	// exists. Record runs before the invoice is persisted (invoice_id NULL);
	// CommitTax calls this with the known id so audit joins + the expiry
	// guard's invoice_id filter resolve.
	LinkInvoice(ctx context.Context, tenantID, invoiceID, providerRef string) error
}

// taxCalculationExpiryMargin is how long before a calculation's expiry the
// commit guard stops using it, so one about to expire isn't sent to Stripe
// just to bounce. The expiry itself is the calculation's own: Stripe Tax's
// expires_at, 90 days after it was made (tax.CalculationUsableUntilSQL).
const taxCalculationExpiryMargin = time.Hour

// commitBudget bounds a tax retry's write: one transaction of local statements on a ctx its caller cannot cancel
// (computeAndPersistInvoiceTax). 30s is the limit the same transaction has on
// an API request. Inside a longer run it ends with that run if that is earlier.
const commitBudget = 30 * time.Second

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
// finalize (ComputeTaxForInvoice), and billing's invoices made now carry
// none. Migration 00299 stops the upgrade on a live usage draft from earlier
// that holds a calculation not recorded at Stripe.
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
	// Backfill invoice_id on the audit row now that the invoice is
	// persisted — Record wrote it during tax application before the
	// invoice existed. The lookup below filters on it, so a failed link
	// would read as "no row" and skip the guard: fail instead.
	if linkErr := e.taxCalcStore.LinkInvoice(ctx, tenantID, invoiceID, calculationID); linkErr != nil {
		return fmt.Errorf("tax expiry guard: link calculation %s to invoice: %w", calculationID, linkErr)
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
// per-line TaxRateBP, TaxAmountCents, Jurisdiction, TaxCode, and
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
// TaxStatus signals whether the calculation succeeded (ok) or was deferred
// because the provider failed under a block-on-failure policy (pending).
// Pending invoices are persisted without tax amounts and are blocked from
// finalize until a retry worker completes the calculation.
type TaxApplication struct {
	// TaxFacts: the shared 13-field calculation bundle (see
	// domain/tax_facts.go) — writers copy it onto invoices as ONE struct
	// assignment instead of 13 hand-mirrored fields.
	domain.TaxFacts
	SubtotalCents int64
	DiscountCents int64
	// TaxInclusive is the pricing terms applyTax was given: for a new
	// invoice, the tenant's setting in the same read that priced it; for a
	// stored invoice, its own TaxInclusive. Set before the provider is
	// called, so an invoice whose tax is left pending records it too. A new
	// invoice's writer copies it onto the invoice; on a stored invoice it is
	// never written back.
	TaxInclusive bool
	// CalculationRecordID is the tax_calculations row the provider's answer
	// was written to, before any invoice exists; empty when none was
	// written. A top-up's create links it to the new invoice (TaxTopup).
	CalculationRecordID string
}

// taxOnFailure is what applyTax does when the provider cannot work out the
// tax.
type taxOnFailure int

const (
	// deferTax stores the invoice with its tax pending; the tax retry
	// calculates again. An invoice billing or an operator makes.
	deferTax taxOnFailure = iota
	// refuseTax returns the failure (taxRefusal), so the caller stores
	// nothing. A top-up, whose tax is always settled.
	refuseTax
)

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
// the tenant's settings: the provider, the tax name and the failure policy.
// Whether prices include tax is never read from them: a stored invoice's own
// TaxInclusive decides its terms (computeAndPersistInvoiceTax), and a top-up
// is always before tax (TaxTopup).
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
// finalize (computeAndPersistInvoiceTax) and a top-up (TaxTopup).
//
// Flow:
//  1. Load the customer billing profile.
//  2. Resolve the Provider (NoneProvider / ManualProvider / StripeTaxProvider).
//  3. Build a tax.Request from the line items, billing profile, and plan-level
//     tax codes collected by the caller via InvoiceLineItem.TaxCode.
//  4. Call Provider.Calculate. On a provider error, deferTax marks the tax
//     pending (zero-tax lines and a classified reason), so finalize stays
//     blocked until a retry calculates again; refuseTax returns the error.
//     Never silently charges zero tax (ADR-041).
//  5. Mutate line items in place with the per-line results. In inclusive
//     mode the provider returns carved net amounts; the engine rewrites
//     AmountCents to that net value so Subtotal - Discount + Tax == gross.
//  6. Persist the calculation to tax_calculations for durable audit.
//
// A zero subtotal is taxed like any other: the provider is called and each
// line it returns is stamped.
func (e *Engine) applyTax(ctx context.Context, ts domain.TenantSettings, inclusive bool, onFailure taxOnFailure, tenantID, customerID, currency string, subtotal int64, lineItems []domain.InvoiceLineItem) (TaxApplication, error) {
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
		TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
		TaxInclusive:  inclusive,
	}
	app.TaxName = ts.TaxName

	// The resolver fails loud (ADR-041): tax_provider=stripe_tax with no
	// wired client, or an unrecognized provider string, returns an error
	// rather than silently substituting manual/none. A Resolve error aborts
	// invoice creation here — surfacing the misconfiguration instead of
	// emitting a wrong-tax invoice.
	provider, err := e.taxProviders.Resolve(ctx, ts)
	if err != nil {
		if onFailure == refuseTax {
			return TaxApplication{}, errs.Unavailable("tax_provider_not_configured",
				"The tax provider in settings can't be used. Choose one that is set up, then try again.", err)
		}
		return TaxApplication{}, fmt.Errorf("resolve tax provider: %w", err)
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
	if err != nil && onFailure == refuseTax {
		return TaxApplication{}, taxRefusal(err)
	}
	if err != nil {
		// Defer the invoice's tax when the provider fails: zero the tax on
		// every line and mark the tax pending. The provider returns an error
		// rather than a guessed tax, so no invoice is charged a wrong tax. A
		// pending invoice stays a draft and cannot be finalized while its tax
		// is pending. The tax retry, or the operator's next finalize,
		// calculates again.
		slog.Warn("tax: provider calculation failed, deferring invoice",
			"error", err, "tenant_id", tenantID, "provider", provider.Name())
		for i := range lineItems {
			lineItems[i].TaxRate = 0
			lineItems[i].TaxAmountCents = 0
			lineItems[i].TotalAmountCents = lineItems[i].AmountCents
		}
		app.TaxStatus = domain.InvoiceTaxPending
		// Classify the provider error into a typed taxonomy so the
		// dashboard banner and webhook consumers can branch on cause
		// (customer-data fix vs provider-outage retry). The pending
		// reason is the cleaned upstream message (Stripe Tax JSON
		// envelope unwrapped) — preserved verbatim in tax_calculations
		// for diagnostic depth.
		app.TaxErrorCode = string(tax.Classify(err))
		app.TaxPendingReason = errs.Clip(tax.CleanMessage(err.Error()), 500)
		// Stamp tax_deferred_at with the instant bound on ctx (the request's,
		// or the billing run's row's). The nil-clock branch serves unit tests
		// that build an Engine without a Clock; production always wires one.
		var deferredAt time.Time
		if e.clock != nil {
			deferredAt = e.clock.Now(ctx)
		} else {
			deferredAt = clock.Now(ctx)
		}
		app.TaxDeferredAt = &deferredAt
		// Persist the failed attempt so operators can see why. Uses a nil
		// result — the store's RecordFromResult handles that by marking the
		// provider "none" with the marshaled request as audit material.
		if e.taxCalcStore != nil {
			if _, perr := e.taxCalcStore.Record(ctx, tenantID, "", req, nil); perr != nil {
				slog.Warn("tax: failed to persist deferred tax_calculations row",
					"error", perr, "tenant_id", tenantID)
			}
		}
		return app, nil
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
	// work it out unchecked from these three.
	if net, ok := addCentsSigned(app.SubtotalCents, -app.DiscountCents); !ok {
		return TaxApplication{}, fmt.Errorf("invoice total: %w", domain.ErrAmountOverflow)
	} else if _, ok := addCentsSigned(net, app.TaxAmountCents); !ok {
		return TaxApplication{}, fmt.Errorf("invoice total with tax: %w", domain.ErrAmountOverflow)
	}

	if e.taxCalcStore != nil {
		recordID, err := e.taxCalcStore.Record(ctx, tenantID, "", req, res)
		if err != nil {
			// Fail when the result has a calculation id to commit, or when the
			// caller refuses rather than defers (a top-up, which must stand
			// with the calculation its tax came from). The expiry check
			// (CheckTaxCalculationUsable) reads this row; with no row it
			// passes, and a calculation too old is sent to Stripe to be refused.
			// Otherwise a manual or none result's row is only a record, so a
			// failed write is only logged.
			if res.CalculationID != "" || onFailure == refuseTax {
				return TaxApplication{}, fmt.Errorf("persist tax calculation %q: %w", res.CalculationID, err)
			}
			slog.Warn("tax: failed to persist tax_calculations row",
				"error", err, "tenant_id", tenantID, "provider", provider.Name())
		}
		app.CalculationRecordID = recordID
	}

	return app, nil
}

// taxRefusal is applyTax's answer, in refuseTax mode, when the provider could
// not work out the tax. The provider's own message names what it refused,
// and the code is tax_ and its class (tax.Classify):
//   - 422 when the provider refused the customer's details or where they
//     are, so fixing the customer is the way on;
//   - 503 otherwise (an outage, the provider's keys), so the same request
//     can be sent again: the caller has stored nothing.
func taxRefusal(err error) error {
	class := tax.Classify(err)
	msg := errs.Clip(tax.CleanMessage(err.Error()), 500)
	switch class {
	case tax.ErrCodeCustomerDataInvalid:
		return errs.Invalid("customer", "The tax provider can't tax this customer: "+msg+
			". Fix the customer's billing details, then try again.").WithCode("tax_" + string(class))
	case tax.ErrCodeJurisdictionUnsupported:
		return errs.Invalid("customer", "The tax provider can't tax this customer's location: "+msg+
			". Add a tax registration for it in Stripe, or fix the customer's address, then try again.").WithCode("tax_" + string(class))
	}
	return errs.Unavailable("tax_"+string(class), "The tax provider could not work out the tax: "+msg+". Try again.", err)
}

// TaxTopup prices a top-up's one line before the top-up is stored. The
// provider taxes the line's price, never as tax-included: a top-up's price
// is always before tax (ADR-078's 2026-12-09 amendment). It returns the line
// with its tax, the top-up's subtotal and tax facts, and the tax_calculations
// row to link to the new invoice.
//
// It refuses rather than defer (refuseTax), so no top-up exists whose tax is
// unknown: Bob could pay one and get no credit (domain.Invoice.OpenForPayment
// admits only a top-up whose tax is ok). Any other failure is a 503 too:
// nothing was stored, so the same request can be sent again.
func (e *Engine) TaxTopup(ctx context.Context, tenantID, customerID, currency string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	ctx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return domain.TopupTax{}, errs.Unavailable("tax_unavailable", "Could not read the account's tax settings. Try again.", err)
	}
	lines := []domain.InvoiceLineItem{line}
	app, err := e.applyTax(ctx, ts, false, refuseTax, tenantID, customerID, currency, line.AmountCents, lines)
	if err != nil {
		if _, ok := errors.AsType[*errs.DomainError](err); ok {
			return domain.TopupTax{}, err
		}
		return domain.TopupTax{}, errs.Unavailable("tax_unavailable", "Could not work out the tax. Try again.", err)
	}
	return domain.TopupTax{
		Line:                lines[0],
		SubtotalCents:       app.SubtotalCents,
		TaxFacts:            app.TaxFacts,
		CalculationRecordID: app.CalculationRecordID,
	}, nil
}

// RetryTaxForInvoice recomputes the tax of a draft invoice and writes the
// new decision atomically. It backs invoice.Service.RetryTax: the operator's
// "Retry tax" action, the tax_retry sweep (RetryPendingTax), and the retries
// started after a Stripe connect or a billing-profile save.
//
// It rewrites the per-line and invoice-level tax fields, so a second call is
// safe; a retry of a pending tax counts in tax_retry_count. A retry that
// succeeds clears TaxPendingReason and TaxErrorCode and lets the draft
// finalize. A retry that fails again writes the new error code, so the
// dashboard banner shows at once whether the fix worked.
//
// It refuses unless:
//   - the invoice is a draft. UpdateTaxAtomic re-checks this under FOR
//     UPDATE: tax can change only on a draft;
//   - tax_status is pending. Only this function checks it:
//     ComputeTaxForInvoice computes tax on a draft whose tax_status is still
//     'ok'.
func (e *Engine) RetryTaxForInvoice(ctx context.Context, tenantID, invoiceID string) (domain.Invoice, error) {
	inv, err := e.invoices.GetInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.Status != domain.InvoiceDraft {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax retry only valid on draft invoices (current: %s)", inv.Status))
	}
	if inv.TaxStatus != domain.InvoiceTaxPending {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax retry only valid when tax_status is pending (current: %s)", inv.TaxStatus))
	}
	return e.computeAndPersistInvoiceTax(ctx, tenantID, invoiceID, inv)
}

// ComputeTaxForInvoice computes (or recomputes) tax for a draft invoice and
// writes it atomically, whatever its tax_status.
//
// The invoice service calls it at finalize for an invoice an operator made
// (domain.Invoice.OperatorComposed: BillingReason "" or manual). An invoice
// billing builds carries no tax (untaxedUsage). An operator's draft takes
// its lines one at a time and has no tax until it is finalized, as in
// Stripe, which computes tax at finalize.
//
// It shares computeAndPersistInvoiceTax with RetryTaxForInvoice; only the
// check before it differs. RetryTaxForInvoice requires tax_status pending,
// because it retries a stuck invoice
// (invoice.Service.RetryTax). This one runs on a fresh draft whose
// tax_status is still the create-time default ('ok'), so it checks only
// that the invoice is a draft.
func (e *Engine) ComputeTaxForInvoice(ctx context.Context, tenantID, invoiceID string) (domain.Invoice, error) {
	inv, err := e.invoices.GetInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.Status != domain.InvoiceDraft {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax compute only valid on draft invoices (current: %s)", inv.Status))
	}
	return e.computeAndPersistInvoiceTax(ctx, tenantID, invoiceID, inv)
}

// computeAndPersistInvoiceTax recomputes tax on the invoice's current line
// items and writes the decision atomically with UpdateTaxAtomic. It serves
// RetryTaxForInvoice and ComputeTaxForInvoice, which check the draft and its
// tax_status first. inv is the invoice the caller loaded for that check,
// passed in to save a second read.
//
// The calculation taxes each line's price, not what the line stores
// (storedTaxBasis): with tax-inclusive prices, a line taxed at build stores
// its net, and taxing that net again would take the tax out twice.
//
// The calculation runs on the caller's ctx. The write runs on a ctx the
// caller cannot cancel, for commitBudget, or until the caller's run ends if
// that is earlier (the post-connect retry's last invoice). pgx commits on the
// transaction's ctx, so an end while the commit is in flight can apply it and
// still return an error. A caller canceled during the calculation writes
// nothing (the ctx.Err check).
func (e *Engine) computeAndPersistInvoiceTax(ctx context.Context, tenantID, invoiceID string, inv domain.Invoice) (domain.Invoice, error) {
	items, err := e.invoices.ListLineItems(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("list line items: %w", err)
	}

	taxCtx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	// A stored invoice's tax is worked out in the terms it was priced in, not
	// the tenant's setting now: a switch applies to invoices priced after it.
	basis, subtotal, err := storedTaxBasis(inv, items)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	taxApp, err := e.applyTax(taxCtx, ts, inv.TaxInclusive, deferTax, tenantID, inv.CustomerID, inv.Currency, subtotal, basis)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	keepEnteredAmounts(inv, basis, items)

	// Read the net subtotal/discount OFF the taxApp result, mirroring the
	// cycle build path (billOnePeriod). In tax-INCLUSIVE mode the
	// calculation carves tax OUT of the line prices, so
	// taxApp.SubtotalCents is the net and taxApp.TaxAmountCents is the
	// portion already embedded in the prices — adding it onto the prices
	// would double-count tax and overstate the total by ~one tax amount. In
	// tax-EXCLUSIVE mode (the common case) taxApp.SubtotalCents passes
	// through unchanged (== inv.SubtotalCents) and the discount is 0.
	// Persisting the net subtotal/discount keeps subtotal − discount + tax
	// == gross, the same invariant the cycle path maintains.
	totalWithTax := taxApp.SubtotalCents - taxApp.DiscountCents + taxApp.TaxAmountCents
	if totalWithTax < 0 {
		totalWithTax = 0
	}

	update := domain.InvoiceTaxRetryUpdate{
		SubtotalCents: taxApp.SubtotalCents,
		DiscountCents: taxApp.DiscountCents,
		// Copy every tax fact in one struct assignment (domain.TaxFacts), so
		// none is dropped on the way to the row.
		TaxFacts:         taxApp.TaxFacts,
		TotalAmountCents: totalWithTax,
		TaxNextRetryAt:   nextTaxRetry(ctx, taxApp.TaxStatus, taxApp.TaxErrorCode, inv.TaxRetryCount),
		// Count no retry unless tax_status was pending before this
		// computation. On a fresh draft (still the create-time 'ok') this is
		// the first attempt, the finalize-time compute of an operator's
		// invoice; counting it would show "Tax retries: 1" on every healthy
		// one-off invoice. The invoice's prior state decides, not the caller:
		//   - RetryTaxForInvoice on a pending draft counts;
		//   - finalizing again a draft whose first compute failed (now
		//     pending) counts too: that compute is a retry.
		// An invoice billing builds is not computed here when it is built,
		// so the counter means "attempts after the first computation" for
		// both kinds of invoice.
		InitialAttempt: inv.TaxStatus != domain.InvoiceTaxPending,
		// Send the subtotal and discount this computation read.
		// UpdateTaxAtomic refuses the write (invoice_lines_changed) if a line
		// added since changed them.
		BasisSubtotalCents: inv.SubtotalCents,
		BasisDiscountCents: inv.DiscountCents,
	}

	if err := ctx.Err(); err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	writeCtx, cancel := run.Detach(ctx, commitBudget)
	defer cancel()
	return e.invoices.UpdateTaxAtomic(writeCtx, tenantID, invoiceID, update, basis)
}

// nextTaxRetry decides whether the reconciler should pick this row
// up again, and when. Three outcomes encoded as a return:
//
//   - ok / exempt: nil → "ready now" (the row leaves the retryable
//     filter anyway because tax_status flips out of pending,
//     so the value doesn't matter; nil keeps the column tidy).
//   - retryable failure (provider_outage / unknown) under cap:
//     now + taxRetryBackoff(attempts). The next reconciler
//     tick that crosses this timestamp picks it up.
//   - non-retryable failure (auth / customer_data / jurisdiction /
//     provider_not_configured): nil. The reconciler skips because
//     the code is outside taxRetryableCodes; nil keeps the row out
//     of any future retry timing logic.
//   - retryable but at-or-over cap: nil. The cap-check in
//     ListPendingTaxRetry stops fetching this row; nil is correct
//     because there's no next retry to schedule.
//
// `attempts` is the number of retries the row has already had
// (i.e. inv.TaxRetryCount BEFORE this retry runs). UpdateTaxAtomic
// increments it server-side.
//
// now is clock.Now(ctx), the instant bound on ctx, so the retry time
// starts from the same instant as the row's other timestamps.
func nextTaxRetry(ctx context.Context, status domain.InvoiceTaxStatus, errCode string, attempts int) *time.Time {
	if status == domain.InvoiceTaxOK {
		return nil
	}
	retryable := false
	for _, c := range taxRetryableCodes() {
		if c == errCode {
			retryable = true
			break
		}
	}
	if !retryable {
		return nil
	}
	// Schedule no next retry when this was the last allowed attempt.
	// attempts is the count before UpdateTaxAtomic adds this one, so it is
	// also this attempt's index in taxRetryBackoff's 0-based schedule.
	if attempts >= maxTaxRetryAttempts-1 {
		return nil
	}
	t := clock.Now(ctx).Add(taxRetryBackoff(attempts))
	return &t
}
