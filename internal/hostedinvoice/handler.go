// Package hostedinvoice serves the public /v1/public/invoices/* surface —
// Stripe's hosted_invoice_url equivalent. The token in the URL is the sole
// credential: no API key, no session cookie. That matches the industry
// standard (Stripe, Lago, Orb, Paddle classic) so email CTAs from T0-16
// can link straight here without the end customer needing an account.
//
// Token resolution runs cross-tenant under TxBypass because the handler
// cannot set a tenant context before it knows which tenant the token
// belongs to. Cross-tenant probing isn't feasible: the token carries 256
// bits of entropy and the underlying column is UNIQUE indexed (see
// migration 0048). Once the invoice is resolved, every subsequent read
// uses that invoice's tenant.
//
// Industry-standard semantics:
//   - Persistent URL: view remains accessible as long as the invoice
//     exists. Paid and voided invoices stay viewable (customers expect to
//     revisit past invoices for their records) but the Pay action is
//     disabled.
//   - Drafts never leak: a token is minted at finalize, and the view
//     returns 404 for a draft. The one exception is an unpaid top-up, which
//     gets its token at create: its page is where the customer buys the
//     credit, and the payment issues it.
//   - Safe projection of tenant branding only: company name, logo URL,
//     brand color, support URL, and registered-business address — enough
//     for customer-facing trust, nothing that could aid a cross-tenant
//     data probe. Tax IDs, invoice-numbering settings, tax configuration,
//     and internal flags stay hidden.
//   - Bill-to block mirrors what the PDF renders so the on-screen view
//     and the downloadable PDF match.
//   - Pay flow hands off to Stripe Checkout (mode=payment) for PCI-scope
//     offload and automatic wallet (Apple Pay / Google Pay) support.
//
// Dependencies are declared as narrow interfaces so the handler can be
// tested with in-memory fakes and coupling flows one way: hostedinvoice
// consumes invoice, customer, settings, credit-note, and a Stripe adapter,
// never the reverse.
package hostedinvoice

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// InvoiceResolver covers the invoice reads the hosted page needs.
// GetByPublicToken returns the invoice + its livemode (the second
// return), looked up under TxBypass since the public route is
// unauthenticated and has no tenant context yet. The livemode is what
// resolveInvoice pins on the request context so every downstream
// RLS-scoped read (line items, customer, settings) hits the right rows.
//
// RefreshTopupTax makes an unpaid top-up's tax current for a charge, or
// refuses (invoice.Service.RefreshTopupTax). Pay calls it before the
// checkout session.
type InvoiceResolver interface {
	GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error)
	GetWithLineItems(ctx context.Context, tenantID, id string) (domain.Invoice, []domain.InvoiceLineItem, error)
	RefreshTopupTax(ctx context.Context, inv domain.Invoice) error
}

// TopupGrantReader reads the credit a paid top-up granted: the amount and
// the expiry (nil: never); found is false when it granted none.
type TopupGrantReader interface {
	TopupGrant(ctx context.Context, tenantID, invoiceID string) (amountCents int64, expiresAt *time.Time, found bool, err error)
}

// CustomerGetter resolves the bill-to block for the hosted invoice.
type CustomerGetter interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// SettingsGetter reads the tenant's public-facing branding.
type SettingsGetter interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// CreditNoteLister is needed by the PDF render path: the PDF stamps
// applied credit notes onto the invoice so the customer can reconcile
// partial credits against the original amount. It returns every issued
// note on the invoice, with no page limit (invoice.IssuedCreditNoteLister).
type CreditNoteLister interface {
	ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// CheckoutSessionCreator is the adapter the Pay button calls. The concrete
// implementation (in adapters.go) wraps *payment.StripeClients and handles
// the livemode lookup from the invoice row before picking the right Stripe
// key. Kept behind an interface so tests don't need a live Stripe client
// and so this package avoids importing internal/payment directly.
type CheckoutSessionCreator interface {
	CreateInvoicePaymentSession(ctx context.Context, tenantID string, inv domain.Invoice, successURL, cancelURL string) (string, error)
}

// StripeReadiness reports whether a tenant has Stripe keys for a mode.
// Implemented by *payment.StripeClients (HasFor). The page offers Pay only
// when it is true: without keys the checkout create fails, and the customer
// used to see a Pay button that answered "failed to create checkout session".
type StripeReadiness interface {
	HasFor(ctx context.Context, tenantID string, livemode bool) (bool, error)
}

// PayUnavailableOnline is pay_unavailable_reason when the invoice is owed
// but it can't be paid online: the seller has no payment provider connected
// for its mode, or this server has no HOSTED_INVOICE_BASE_URL for Stripe to
// send the customer back to.
const PayUnavailableOnline = errs.CodeOnlinePaymentUnavailable

// PayUnavailableBelowMinimum is pay_unavailable_reason when Stripe refused to
// charge the invoice because the amount is below its minimum charge
// (domain.ErrBelowMinimumCharge): no card can pay it online.
const PayUnavailableBelowMinimum = domain.BelowMinimumCode

// PayUnavailablePaidFromCredit is pay_unavailable_reason for a usage invoice
// that is owed (domain.Invoice.PaidFromCreditOnly): no card is charged for
// it, and the customer's next credit purchase pays it.
const PayUnavailablePaidFromCredit = domain.PaidFromCreditCode

type Handler struct {
	invoices    InvoiceResolver
	customers   CustomerGetter
	settings    SettingsGetter
	creditNotes CreditNoteLister
	topupGrants TopupGrantReader
	stripe      CheckoutSessionCreator
	stripeReady StripeReadiness
	// baseURL is the hosted invoice page's origin (HOSTED_INVOICE_BASE_URL),
	// e.g. https://billing.example.com. Stripe Checkout sends the customer
	// back there. Empty means there is no page to send them to, so the page
	// offers no Pay button and checkout is refused.
	baseURL string
	// noBaseWarned makes the "no address" warning print once per process,
	// not on every page view.
	noBaseWarned sync.Once
}

type Deps struct {
	Invoices    InvoiceResolver
	Customers   CustomerGetter
	Settings    SettingsGetter
	CreditNotes CreditNoteLister
	// TopupGrants reads the grant a paid top-up funded, whose expiry the
	// page states. Required. Satisfied by credit.PostgresStore.
	TopupGrants TopupGrantReader
	Stripe      CheckoutSessionCreator
	// StripeReady is optional; nil treats a wired Stripe adapter as ready.
	StripeReady StripeReadiness
	BaseURL     string
}

func New(deps Deps) *Handler {
	if deps.TopupGrants == nil {
		panic("hostedinvoice.New: TopupGrants is required: a paid top-up's page states its grant's expiry")
	}
	return &Handler{
		invoices:    deps.Invoices,
		customers:   deps.Customers,
		settings:    deps.Settings,
		creditNotes: deps.CreditNotes,
		topupGrants: deps.TopupGrants,
		stripe:      deps.Stripe,
		stripeReady: deps.StripeReady,
		baseURL:     deps.BaseURL,
	}
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/{token}", h.viewInvoice)
	r.Post("/{token}/checkout", h.createCheckoutSession)
	r.Get("/{token}/pdf", h.downloadPDF)
	return r
}

// ---- Response shapes ----

// HostedInvoicePayload is the safe, presentation-shaped projection the SPA
// consumes. Deliberately excludes internal IDs (subscription_id, stripe
// payment-intent id), Stripe metadata, and anything partner-operational.
// Customers see what they need to understand what they owe and what was
// delivered — nothing more.
type HostedInvoicePayload struct {
	Invoice   viewInvoice    `json:"invoice"`
	LineItems []viewLineItem `json:"line_items"`
	BillTo    viewBillTo     `json:"bill_to"`
	Branding  viewBranding   `json:"branding"`
	// CreditNotes are the invoice's issued credit notes, as the PDF prints
	// them, so total minus credit notes minus what was paid adds up to the
	// amount due (M-04). Empty, never absent.
	CreditNotes []viewCreditNote `json:"credit_notes"`
	// PayEnabled is a convenience flag for the SPA. Equivalent to
	// "invoice.status == finalized && amount_due > 0", but computed
	// server-side so the rule lives in one place.
	PayEnabled bool `json:"pay_enabled"`
	// Topup is set for a top-up: the credit it sells, which the page shows
	// in place of an amount due ("You pay $X. You get $Y of credit"). Absent
	// for every other invoice.
	Topup *viewTopup `json:"topup,omitempty"`
	// PayUnavailableReason says why an owed invoice has no Pay button:
	// "online_payment_unavailable" when it can't be paid online (no payment
	// provider connected, or no hosted invoice address on this server), or
	// the below-minimum code. Empty when Pay is enabled, or when nothing is
	// owed.
	PayUnavailableReason string `json:"pay_unavailable_reason,omitempty"`
	// Livemode marks whether this invoice is real money. The SPA shows a
	// "Test mode" banner when false — an unmarked test invoice is
	// indistinguishable from a real one to the customer it's sent to
	// (Stripe Checkout self-discloses test mode the same way).
	Livemode bool `json:"livemode"`
}

type viewInvoice struct {
	InvoiceNumber       string     `json:"invoice_number"`
	Status              string     `json:"status"`
	PaymentStatus       string     `json:"payment_status"`
	Currency            string     `json:"currency"`
	SubtotalCents       int64      `json:"subtotal_cents"`
	DiscountCents       int64      `json:"discount_cents"`
	TaxAmountCents      int64      `json:"tax_amount_cents"`
	TaxRate             float64    `json:"tax_rate"` // ADR-042/043: percent rate (4-decimal precision).
	TaxName             string     `json:"tax_name,omitempty"`
	TaxReverseCharge    bool       `json:"tax_reverse_charge,omitempty"`
	TaxExemptReason     string     `json:"tax_exempt_reason,omitempty"`
	TotalAmountCents    int64      `json:"total_amount_cents"`
	AmountDueCents      int64      `json:"amount_due_cents"`
	AmountPaidCents     int64      `json:"amount_paid_cents"`
	CreditsAppliedCents int64      `json:"credits_applied_cents"`
	IssuedAt            *time.Time `json:"issued_at,omitempty"`
	DueAt               *time.Time `json:"due_at,omitempty"`
	PaidAt              *time.Time `json:"paid_at,omitempty"`
	VoidedAt            *time.Time `json:"voided_at,omitempty"`
	// BillingTimezone lets the PUBLIC hosted page render the civil-day dates
	// above (Issued/Due/Paid/Voided) in the invoice's billing timezone (ADR-077).
	// The page is unauthenticated, so the SPA never learns the tenant timezone
	// on its own — without this it would fall back to the *viewer's* browser zone
	// and could print a due date a day off from (and contradicting) the PDF.
	BillingTimezone string `json:"billing_timezone,omitempty"`
	Memo            string `json:"memo,omitempty"`
	Footer          string `json:"footer,omitempty"`
}

// viewCreditNote is an issued credit note as the customer sees it. One
// issued before payment lowered what is owed (BeforePayment). One issued
// after payment shows what came back and how, and is listed only once at
// least one part has settled: a credit to the balance and an amount settled
// outside Hardcount settle at once, a card refund when Stripe confirms it
// (the PDF's rule, invoice.RenderPDF).
type viewCreditNote struct {
	Number        string `json:"number"`
	AmountCents   int64  `json:"amount_cents"`
	BeforePayment bool   `json:"before_payment"`
	// After payment: the card refund once it succeeded, the credit added to
	// the customer's balance, and an amount settled another way, or returned
	// by the customer's bank in a dispute (domain.CreditNote.ReturnedByBank).
	RefundedCents       int64 `json:"refunded_cents,omitempty"`
	CreditedCents       int64 `json:"credited_cents,omitempty"`
	SettledOutsideCents int64 `json:"settled_outside_cents,omitempty"`
	ReturnedByBankCents int64 `json:"returned_by_bank_cents,omitempty"`
}

func toViewCreditNotes(notes []domain.CreditNote) []viewCreditNote {
	out := make([]viewCreditNote, 0, len(notes))
	for _, cn := range notes {
		v := viewCreditNote{Number: cn.CreditNoteNumber, AmountCents: cn.TotalCents}
		if cn.RefundAmountCents == 0 && cn.CreditAmountCents == 0 && cn.OutOfBandAmountCents == 0 {
			v.BeforePayment = true
			out = append(out, v)
			continue
		}
		if cn.RefundStatus == domain.RefundSucceeded {
			v.RefundedCents = cn.RefundAmountCents
		}
		v.CreditedCents = cn.CreditAmountCents
		if cn.ReturnedByBank {
			v.ReturnedByBankCents = cn.OutOfBandAmountCents
		} else {
			v.SettledOutsideCents = cn.OutOfBandAmountCents
		}
		if v.RefundedCents+v.CreditedCents+v.SettledOutsideCents+v.ReturnedByBankCents > 0 {
			out = append(out, v)
		}
	}
	return out
}

// viewTopup is the credit a top-up sells, as the customer sees it.
type viewTopup struct {
	CreditCents int64 `json:"credit_cents"`
	// CreditValidDays is how long the credit stays usable after the payment;
	// null: it never expires. Validity is the sentence that says so: on a
	// paid top-up, its grant's expiry.
	CreditValidDays *int   `json:"credit_valid_days"`
	Validity        string `json:"validity"`
}

// paidGrant is the grant a paid top-up funded, read from the credit ledger.
type paidGrant struct {
	expiresAt *time.Time
}

func toViewTopup(inv domain.Invoice, items []domain.InvoiceLineItem, grant *paidGrant, now time.Time) *viewTopup {
	if inv.BillingReason != domain.BillingReasonTopup {
		return nil
	}
	c, ok := domain.TopupCreditOf(items)
	if !ok {
		return nil
	}
	v := &viewTopup{CreditCents: c.CreditCents, CreditValidDays: c.ValidDays, Validity: domain.CreditValidityLine(c.ValidDays)}
	if grant != nil {
		v.Validity = domain.CreditExpiryLine(grant.expiresAt, now, domain.LoadLocationOrUTC(inv.BillingTimezone))
	}
	return v
}

// paidTopupGrant reads the grant of a paid top-up, whose credit lasts as long
// as the grant does: its line is only the offer. nil for any other invoice.
func (h *Handler) paidTopupGrant(ctx context.Context, inv domain.Invoice) (*paidGrant, error) {
	if !inv.IsPaidTopup() {
		return nil, nil
	}
	_, expires, found, err := h.topupGrants.TopupGrant(ctx, inv.TenantID, inv.ID)
	if err != nil || !found {
		return nil, err
	}
	return &paidGrant{expiresAt: expires}, nil
}

type viewLineItem struct {
	Description string `json:"description"`
	// Quantity is the line's exact quantity as a decimal string
	// (InvoiceLineItem.ExactQuantity): 1.5 GPU-hours is "1.5", never the
	// truncated 1 against the full amount.
	Quantity string `json:"quantity"`
	// UnitAmountDecimal is the full-precision per-unit price (decimal cents),
	// so the public page renders sub-cent rates (e.g. $0.003) instead of a
	// whole-cent price collapsing them to "$0.00" (ADR-054).
	UnitAmountDecimal string `json:"unit_amount_decimal"`
	// MeterUnit lets the public page render token rates per-1M
	// ("$3.00 / 1M tokens"), matching the operator dashboard and the PDF.
	MeterUnit        string `json:"meter_unit,omitempty"`
	AmountCents      int64  `json:"amount_cents"`
	TaxAmountCents   int64  `json:"tax_amount_cents,omitempty"`
	TotalAmountCents int64  `json:"total_amount_cents"`
	Currency         string `json:"currency"`
}

type viewBillTo struct {
	Name         string `json:"name,omitempty"`
	Email        string `json:"email,omitempty"`
	AddressLine1 string `json:"address_line1,omitempty"`
	AddressLine2 string `json:"address_line2,omitempty"`
	City         string `json:"city,omitempty"`
	State        string `json:"state,omitempty"`
	PostalCode   string `json:"postal_code,omitempty"`
	Country      string `json:"country,omitempty"`
}

type viewBranding struct {
	CompanyName         string `json:"company_name,omitempty"`
	CompanyEmail        string `json:"company_email,omitempty"`
	CompanyPhone        string `json:"company_phone,omitempty"`
	CompanyAddressLine1 string `json:"company_address_line1,omitempty"`
	CompanyAddressLine2 string `json:"company_address_line2,omitempty"`
	CompanyCity         string `json:"company_city,omitempty"`
	CompanyState        string `json:"company_state,omitempty"`
	CompanyPostalCode   string `json:"company_postal_code,omitempty"`
	CompanyCountry      string `json:"company_country,omitempty"`
	LogoURL             string `json:"logo_url,omitempty"`
	BrandColor          string `json:"brand_color,omitempty"`
	SupportURL          string `json:"support_url,omitempty"`
}

// ---- Handlers ----

// resolveInvoice is the shared head of every handler: token → invoice,
// with the draft-never-leaks guard. Returns (invoice, false) and has
// already written the response on error; callers just return.
func (h *Handler) resolveInvoice(w http.ResponseWriter, r *http.Request) (domain.Invoice, bool) {
	token := chi.URLParam(r, "token")
	if token == "" {
		respond.NotFound(w, r, "invoice")
		return domain.Invoice{}, false
	}
	inv, livemode, err := h.invoices.GetByPublicToken(r.Context(), token)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return domain.Invoice{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: token resolve", "error", err)
		respond.InternalError(w, r)
		return domain.Invoice{}, false
	}
	// Drafts must never be reachable via a public URL, except an unpaid
	// top-up, whose page is where it is paid. Only finalize and a top-up's
	// create mint a token, but belt-and-suspenders: any other draft gets a
	// 404 rather than leak draft state to the public.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.NotFound(w, r, "invoice")
		return domain.Invoice{}, false
	}
	// Pin the request context to the invoice's livemode so every
	// subsequent TxTenant read (line items, customer, settings, credit
	// notes) opens with the correct mode and RLS picks up the right
	// rows. Without this the public route defaulted to live and a
	// test-mode invoice's line items query 404'd at the data layer —
	// 500 to the customer who clicked the email CTA. GetByPublicToken
	// itself is mode-agnostic (TxBypass per the package doc); the pin
	// has to happen here, after we know the row's livemode.
	*r = *r.WithContext(postgres.WithLivemode(r.Context(), livemode))
	return inv, true
}

func (h *Handler) viewInvoice(w http.ResponseWriter, r *http.Request) {
	inv, ok := h.resolveInvoice(w, r)
	if !ok {
		return
	}

	// Line items: needed by the SPA to render the itemization. Pull with
	// the invoice's own tenantID (not from request ctx, which has none).
	_, items, err := h.invoices.GetWithLineItems(r.Context(), inv.TenantID, inv.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: list line items",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	// Bill-to and company blocks come from the same resolver as the PDF
	// (invoice.BuildPDFContext): an issued invoice shows the details it was
	// issued with (ADR-109), and one issued before migration 0177 falls back
	// to live rows. Only the projection below leaves the server, so no
	// tenant_id leaks.
	bt, ci, _ := invoice.BuildPDFContext(r.Context(), h.customers, h.settings, nil, inv.TenantID, inv)
	billTo := viewBillTo{
		Name:         bt.Name,
		Email:        bt.Email,
		AddressLine1: bt.AddressLine1,
		AddressLine2: bt.AddressLine2,
		City:         bt.City,
		State:        bt.State,
		PostalCode:   bt.PostalCode,
		Country:      bt.Country,
	}
	branding := viewBranding{
		CompanyName:         ci.Name,
		CompanyEmail:        ci.Email,
		CompanyPhone:        ci.Phone,
		CompanyAddressLine1: ci.AddressLine1,
		CompanyAddressLine2: ci.AddressLine2,
		CompanyCity:         ci.City,
		CompanyState:        ci.State,
		CompanyPostalCode:   ci.PostalCode,
		CompanyCountry:      ci.Country,
		BrandColor:          ci.BrandColor,
	}
	// Logo and support link are branding, not issued content: always live.
	if h.settings != nil {
		if ts, err := h.settings.Get(r.Context(), inv.TenantID); err == nil {
			branding.LogoURL = ts.LogoURL
			branding.SupportURL = ts.SupportURL
		}
	}

	// A page without its credit notes shows totals that don't add up, so a
	// failed read is an error, not an empty list.
	if h.creditNotes == nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: no credit note lister wired")
		respond.InternalError(w, r)
		return
	}
	notes, err := h.creditNotes.ListIssued(r.Context(), inv.TenantID, inv.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: list credit notes",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	owed := payEnabled(inv)
	live, err := postgres.Livemode(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: view", "error", err)
		respond.InternalError(w, r)
		return
	}
	online := false
	if owed {
		online, err = h.onlinePaymentReady(r.Context(), inv)
		if err != nil {
			slog.ErrorContext(r.Context(), "hostedinvoice: read Stripe connection", "error", err)
			respond.InternalError(w, r)
			return
		}
	}
	grant, err := h.paidTopupGrant(r.Context(), inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: read the top-up's grant", "invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}
	belowMinimum := inv.BelowStripeMinimum()
	fromCredit := inv.PaidFromCreditOnly() && inv.OpenForPayment() && inv.AmountDueCents > 0
	respond.JSON(w, r, http.StatusOK, HostedInvoicePayload{
		Invoice:              toViewInvoice(inv),
		LineItems:            toViewLineItems(items),
		BillTo:               billTo,
		Branding:             branding,
		CreditNotes:          toViewCreditNotes(notes),
		PayEnabled:           owed && online && !belowMinimum,
		Topup:                toViewTopup(inv, items, grant, time.Now()), // wall clock: whether the credit has expired yet, for display
		PayUnavailableReason: payUnavailableReason(owed, online, belowMinimum, fromCredit),
		// resolveToken pinned the row's livemode onto the request ctx.
		Livemode: live,
	})
}

// createCheckoutSession is the Pay button target. Creates a Stripe Checkout
// Session in payment mode for the invoice's outstanding amount. Tax is
// already computed on the invoice (Hardcount owns the tax decision, not
// Stripe), so the session uses a pre-totaled price_data line item and
// does not enable Stripe's automatic_tax.
func (h *Handler) createCheckoutSession(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	inv, ok := h.resolveInvoice(w, r)
	if !ok {
		return
	}
	if !payEnabled(inv) {
		// Clear error rather than 200-with-no-url: the SPA surfaces this
		// as the paid/voided banner, but a rogue direct POST deserves an
		// honest state code so integrators know the operation was rejected.
		respond.Error(w, r, http.StatusConflict, "not_payable",
			"invoice is not in a payable state")
		return
	}
	if inv.BelowStripeMinimum() {
		// Stripe's latest answer for this amount was that it is below its
		// minimum charge, so a Checkout Session would most likely be refused
		// too. The page hides Pay in this state; a direct POST gets the same
		// answer the session create would. The operator's Collect payment
		// asks Stripe again, and a different answer clears the stamp.
		respond.FromError(w, r, domain.ErrBelowMinimumCharge, "invoice")
		return
	}
	if h.stripe == nil {
		// Deployed without Stripe (dev / staging without keys). Surface
		// a 503 rather than 500: the state is a known operator misconfig,
		// not a bug.
		respond.Error(w, r, http.StatusServiceUnavailable, "stripe_unavailable",
			"payment processing is not configured")
		return
	}
	online, err := h.onlinePaymentReady(r.Context(), inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: read Stripe connection", "error", err)
		respond.InternalError(w, r)
		return
	}
	if !online {
		// The tenant has no Stripe keys for this mode. The page hides Pay in
		// this state; a direct POST gets the same answer as a 409 the page
		// can explain, not a 502 "failed to create checkout session".
		respond.Error(w, r, http.StatusConflict, PayUnavailableOnline,
			"online payment is not set up for this invoice")
		return
	}

	successURL, cancelURL, err := h.checkoutReturnURLs(inv.PublicToken)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	// The hosted-invoice token IS a customer credential — stamp the
	// customer actor so the checkout-claim audit row (ADR-090, emitted in
	// the claim tx downstream) attributes to the customer, not "System".
	ctx := auth.WithCustomerActor(r.Context(), inv.CustomerID)
	if err := h.invoices.RefreshTopupTax(ctx, inv); err != nil {
		refuseTopupTax(w, r, inv.ID, err)
		return
	}
	sessionURL, err := h.stripe.CreateInvoicePaymentSession(ctx, inv.TenantID, inv, successURL, cancelURL)
	if err != nil {
		// Typed claim-protocol outcomes get honest 409s (ADR-068), not a
		// misleading stripe_error 502: the invoice settled/voided under us,
		// or a charge is mid-flight (the auto-charge sweep or Collect racing
		// the Pay click, or a drifted session the customer just completed) —
		// retrying won't help, and paying again is exactly the double
		// charge this protocol prevents.
		if errs.Code(err) == errs.CodeStripeNotConnected {
			// Disconnected between the readiness check above and here: the
			// same answer as the check, not the operator's sentence.
			respond.Error(w, r, http.StatusConflict, PayUnavailableOnline,
				"online payment is not set up for this invoice")
			return
		}
		if errors.Is(err, errs.ErrInvalidState) {
			respond.FromError(w, r, err, "invoice")
			return
		}
		slog.ErrorContext(r.Context(), "hostedinvoice: checkout session create",
			"invoice_id", inv.ID, "tenant_id", inv.TenantID, "error", err)
		respond.Error(w, r, http.StatusBadGateway, "stripe_error",
			"failed to create checkout session")
		return
	}

	respond.JSON(w, r, http.StatusOK, CheckoutResponse{URL: sessionURL})
}

// refuseTopupTax answers RefreshTopupTax's refusal to the customer. The code
// passes through, for the page's copy; the message is the page's own, since
// the service writes its message for the operator. A 503 is logged and asks
// for a retry after a second, as respond.FromError's does.
func refuseTopupTax(w http.ResponseWriter, r *http.Request, invoiceID string, err error) {
	code := errs.Code(err)
	switch {
	case code == invoice.TopupTotalChangedCode:
		respond.Error(w, r, http.StatusConflict, code,
			"the total changed when its tax was worked out again; nothing was charged")
	case errors.Is(err, errs.ErrInvalidState):
		if code == "" {
			code = "invalid_state"
		}
		respond.Error(w, r, http.StatusConflict, code, "this offer can't be paid now; nothing was charged")
	case errors.Is(err, errs.ErrValidation):
		respond.Error(w, r, http.StatusUnprocessableEntity, code,
			"the tax for this customer could not be worked out; nothing was charged")
	case errors.Is(err, errs.ErrUnavailable):
		slog.ErrorContext(r.Context(), "hostedinvoice: top-up tax unavailable", "invoice_id", invoiceID, "error", err)
		w.Header().Set("Retry-After", "1")
		respond.Error(w, r, http.StatusServiceUnavailable, code, "the tax could not be worked out; nothing was charged")
	default:
		slog.ErrorContext(r.Context(), "hostedinvoice: refresh top-up tax", "invoice_id", invoiceID, "error", err)
		respond.InternalError(w, r)
	}
}

// CheckoutResponse is POST /v1/public/invoices/{token}/checkout: the Stripe
// Checkout page to send the customer to.
type CheckoutResponse struct {
	URL string `json:"url"`
}

func (h *Handler) downloadPDF(w http.ResponseWriter, r *http.Request) {
	inv, ok := h.resolveInvoice(w, r)
	if !ok {
		return
	}
	if err := invoice.DocumentRefusal(inv); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	_, items, err := h.invoices.GetWithLineItems(r.Context(), inv.TenantID, inv.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: pdf line items",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	// One shared context builder across emailed/downloaded/hosted PDFs
	// (invoice.BuildPDFContext). BillingPeriodDisplay is already set:
	// Service.GetByPublicToken runs the same read decorator as every other
	// invoice read.
	bt, ci, cnInfos := invoice.BuildPDFContext(r.Context(), h.customers, h.settings, h.creditNotes, inv.TenantID, inv)

	pdfBytes, err := invoice.RenderPDF(r.Context(), inv, items, bt, cnInfos, ci)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: pdf render",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=\""+inv.InvoiceNumber+".pdf\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

// ---- Helpers ----

// checkoutReturnURLs builds the success and cancel redirects for Stripe
// Checkout. Both point back to the hosted invoice page so the customer
// lands on the same URL they came from. Success carries ?paid=1 as a UI
// hint — the authoritative payment state comes from the Stripe webhook,
// but the flag lets the SPA render the thank-you view immediately instead
// of waiting a beat for the status to refresh.
// The caller has already checked onlinePaymentReady, which refuses an empty
// baseURL. The error is a baseURL that does not parse, which start-up
// refuses for HOSTED_INVOICE_BASE_URL.
func (h *Handler) checkoutReturnURLs(token string) (successURL, cancelURL string, err error) {
	if successURL, err = weblink.Build(h.baseURL, url.Values{"paid": {"1"}}, "invoice", token); err != nil {
		return "", "", err
	}
	cancelURL, err = weblink.Build(h.baseURL, nil, "invoice", token)
	return successURL, cancelURL, err
}

// payEnabled encodes the "can the customer click Pay" rule in one place.
// An invoice open for payment (domain.Invoice.OpenForPayment) with a positive
// amount_due is payable. Paid invoices aren't (already settled). Voided invoices aren't
// (no longer owed).
// amount_due=0 isn't payable either — that's a credit-fully-covered
// invoice, not a Pay action. Nor is a usage invoice: no card is charged for
// it (PaidFromCreditOnly).
func payEnabled(inv domain.Invoice) bool {
	// PaymentInFlight is load-bearing here, not decorative. An invoice whose
	// payment is 'processing' or 'unknown' may have a live PaymentIntent, so the
	// claim inside the checkout store refuses it — and without this term the page
	// happily rendered a Pay button that answered 409 when the customer pressed
	// it. A button that cannot do what it says is the UI-lies class, and on the
	// one page a paying customer sees.
	return inv.OpenForPayment() &&
		inv.AmountDueCents > 0 &&
		!inv.PaymentInFlight() &&
		!inv.PaidFromCreditOnly()
}

// onlinePaymentReady reports whether the seller can take this invoice's
// payment online. That needs a Stripe adapter, a hosted invoice address for
// Stripe to send the customer back to, and Stripe keys for the invoice's
// mode (pinned on ctx by resolveInvoice).
func (h *Handler) onlinePaymentReady(ctx context.Context, inv domain.Invoice) (bool, error) {
	if h.stripe == nil {
		return false, nil
	}
	if h.baseURL == "" {
		h.noBaseWarned.Do(func() {
			slog.WarnContext(ctx, "HOSTED_INVOICE_BASE_URL NOT SET — a customer opened a hosted invoice page, and it offers no Pay button, because Stripe would have no page to send them back to. Set it to the hosted invoice page's address (e.g. https://billing.example.com) and restart.",
				"tenant_id", inv.TenantID)
		})
		return false, nil
	}
	if h.stripeReady == nil {
		return true, nil
	}
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	return h.stripeReady.HasFor(ctx, inv.TenantID, live)
}

// payUnavailableReason is set only when money is owed but can't be paid
// online, so the page says why instead of nothing: a usage invoice is paid
// from credit (fromCredit), the amount is below Stripe's minimum charge, or
// onlinePaymentReady is false.
func payUnavailableReason(owed, online, belowMinimum, fromCredit bool) string {
	switch {
	case fromCredit:
		return PayUnavailablePaidFromCredit
	case owed && belowMinimum:
		return PayUnavailableBelowMinimum
	case owed && !online:
		return PayUnavailableOnline
	}
	return ""
}

func toViewInvoice(inv domain.Invoice) viewInvoice {
	return viewInvoice{
		InvoiceNumber:       inv.InvoiceNumber,
		Status:              string(inv.Status),
		PaymentStatus:       string(inv.PaymentStatus),
		Currency:            inv.Currency,
		SubtotalCents:       inv.SubtotalCents,
		DiscountCents:       inv.DiscountCents,
		TaxAmountCents:      inv.TaxAmountCents,
		TaxRate:             inv.TaxRate,
		TaxName:             inv.TaxName,
		TaxReverseCharge:    inv.TaxReverseCharge,
		TaxExemptReason:     inv.TaxExemptReason,
		TotalAmountCents:    inv.TotalAmountCents,
		AmountDueCents:      inv.AmountDueCents,
		AmountPaidCents:     inv.AmountPaidCents,
		CreditsAppliedCents: inv.CreditsAppliedCents,
		IssuedAt:            inv.IssuedAt,
		DueAt:               inv.DueAt,
		PaidAt:              inv.PaidAt,
		VoidedAt:            inv.VoidedAt,
		BillingTimezone:     inv.BillingTimezone,
		Memo:                inv.Memo,
		Footer:              inv.Footer,
	}
}

func toViewLineItems(items []domain.InvoiceLineItem) []viewLineItem {
	out := make([]viewLineItem, 0, len(items))
	for _, it := range items {
		out = append(out, viewLineItem{
			Description:       it.Description,
			Quantity:          it.ExactQuantity().String(),
			UnitAmountDecimal: it.DisplayUnitAmountDecimal().String(),
			MeterUnit:         it.MeterUnit,
			AmountCents:       it.AmountCents,
			TaxAmountCents:    it.TaxAmountCents,
			TotalAmountCents:  it.TotalAmountCents,
			Currency:          it.Currency,
		})
	}
	return out
}
