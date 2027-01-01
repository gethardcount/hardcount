// Package hostedinvoice serves the public page of an invoice, under
// /v1/public/invoices: view it, pay it, download its PDF. The token in the URL
// is the only credential, so a link in an email works for a customer who has
// no account.
//
// The invoice is looked up under TxBypass, because its tenant is not known
// before. The token is 256 random bits, so no one can guess one. Every read
// after that is for the invoice's own tenant and mode.
//
// Rules:
//
//   - The link works as long as the invoice exists. A paid or void invoice can
//     be viewed but not paid.
//   - A draft is a 404, except an unpaid top-up, whose page is where it is
//     paid.
//   - Of the tenant, the page shows only the name, logo, color, support link
//     and address. Of the invoice, it shows what the PDF shows.
//   - Paying happens on Stripe's own page, so no card data reaches Hardcount.
//
// This package uses invoice, customer, settings, credit notes and Stripe
// through small interfaces. None of them may import it.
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
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// InvoiceResolver reads invoices. GetByPublicToken finds one by its token,
// without a tenant, and also returns its mode: resolveInvoice puts that on
// ctx, or the reads after it would look in the wrong mode.
type InvoiceResolver interface {
	GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error)
	GetWithLineItems(ctx context.Context, tenantID, id string) (domain.Invoice, []domain.InvoiceLineItem, error)
}

// TopupGrantReader reads the credit a paid top-up gave: the amount, and when
// it expires (nil: never). found is false when it gave none.
type TopupGrantReader interface {
	TopupGrant(ctx context.Context, tenantID, invoiceID string) (amountCents int64, expiresAt *time.Time, found bool, err error)
}

// CustomerReader reads the customer, for the page's bill-to part.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// SettingsReader reads the tenant's settings, for its name, logo and address.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// CreditNoteLister lists every issued credit note of an invoice, without a
// page limit. The page and the PDF show them, so the customer can see how the
// amount due came about.
type CreditNoteLister interface {
	ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// CheckoutSessionCreator makes the Stripe page the Pay button leads to, and
// returns its address. *payment.PaymentPage implements it.
type CheckoutSessionCreator interface {
	CreateInvoicePaymentSession(ctx context.Context, tenantID string, inv domain.Invoice, successURL, cancelURL string) (string, error)
}

// StripeReadiness reports whether the tenant's Stripe key for a mode can take
// a card. The page shows Pay only when it can. *payment.StripeClients
// implements it.
type StripeReadiness interface {
	KeyStateFor(ctx context.Context, tenantID string, livemode bool) (domain.StripeKeyState, error)
}

// PayUnavailableOnline: the invoice is owed and cannot be paid online. Either
// the seller has no working Stripe connection for its mode, or this server has
// no HOSTED_INVOICE_BASE_URL for Stripe to send the customer back to.
const PayUnavailableOnline = errs.CodeOnlinePaymentUnavailable

// PayUnavailablePaidFromCredit: a usage invoice. No card is charged for it;
// the customer's next credit purchase pays it.
const PayUnavailablePaidFromCredit = domain.PaidFromCreditCode

// PayUnavailableTopupTooOld: an unpaid top-up that is too old to be paid
// (domain.Invoice.TopupTooOld).
const PayUnavailableTopupTooOld = domain.TopupTooOldCode

type Handler struct {
	invoices    InvoiceResolver
	customers   CustomerReader
	settings    SettingsReader
	creditNotes CreditNoteLister
	topupGrants TopupGrantReader
	stripe      CheckoutSessionCreator
	stripeReady StripeReadiness
	// baseURL is the address of the invoice pages (HOSTED_INVOICE_BASE_URL),
	// such as https://billing.example.com. Stripe sends the customer back
	// there. When it is empty, no invoice can be paid online.
	baseURL string
	// noBaseWarned makes the warning about an empty baseURL print once and not
	// on every view.
	noBaseWarned sync.Once
}

type Deps struct {
	Invoices    InvoiceResolver
	Customers   CustomerReader
	Settings    SettingsReader
	CreditNotes CreditNoteLister
	// TopupGrants reads the credit a paid top-up gave, for its expiry.
	// Required.
	TopupGrants TopupGrantReader
	// Stripe creates the payment page behind Pay. Required.
	Stripe CheckoutSessionCreator
	// StripeReady says whether the seller's Stripe key works; Pay is shown
	// only then. Required.
	StripeReady StripeReadiness
	BaseURL     string
}

// New returns the handler. It panics when a required part is missing, so the
// server does not start.
func New(deps Deps) *Handler {
	if deps.TopupGrants == nil {
		panic("hostedinvoice.New: TopupGrants is required: a paid top-up's page states its grant's expiry")
	}
	if deps.Stripe == nil {
		panic("hostedinvoice.New: Stripe is required: Pay creates a Stripe payment page")
	}
	if deps.StripeReady == nil {
		panic("hostedinvoice.New: StripeReady is required: Pay is offered only with the seller's Stripe key connected")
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

// HostedInvoicePayload is everything the page receives: what the customer owes
// and what they got. Anyone with the link can read it, so never add internal
// IDs, Stripe data or notes for the operator.
type HostedInvoicePayload struct {
	Invoice   viewInvoice    `json:"invoice"`
	LineItems []viewLineItem `json:"line_items"`
	BillTo    viewBillTo     `json:"bill_to"`
	Branding  viewBranding   `json:"branding"`
	// CreditNotes are the invoice's issued credit notes, as on the PDF, so
	// total − credit notes − paid is the amount due. Empty, never absent.
	CreditNotes []viewCreditNote `json:"credit_notes"`
	// PayEnabled is true when the customer can pay online now: the invoice can
	// take a payment (payEnabled), is not a top-up that is too old, and the
	// seller can take a card (onlinePaymentReady).
	PayEnabled bool `json:"pay_enabled"`
	// Topup is the credit a top-up sells. The page shows it in place of an
	// amount due ("You pay $X. You get $Y of credit"). Absent for every other
	// invoice.
	Topup *viewTopup `json:"topup,omitempty"`
	// PayUnavailableReason says why an invoice that is owed has no Pay button.
	// It is one of the PayUnavailable constants, or empty.
	PayUnavailableReason string `json:"pay_unavailable_reason,omitempty"`
	// Livemode is false for a test invoice. The page then says "Test mode", or
	// the customer could take it for a real one.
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
	// BillingTimezone is the time zone to show the dates above in (ADR-077).
	// Without it the page would use the browser's zone, and a due date could
	// be a day off from the PDF's.
	BillingTimezone string `json:"billing_timezone,omitempty"`
	Memo            string `json:"memo,omitempty"`
	Footer          string `json:"footer,omitempty"`
}

// viewCreditNote is a credit note as the customer sees it. One issued before
// the payment lowered what is owed (BeforePayment). One issued after shows
// what came back and how.
//
// The second kind is listed once a part of it has arrived, as on the PDF.
// Credit, and an amount settled outside Hardcount, arrive at once. A card
// refund does when Stripe confirms it.
type viewCreditNote struct {
	Number        string `json:"number"`
	AmountCents   int64  `json:"amount_cents"`
	BeforePayment bool   `json:"before_payment"`
	// After the payment: the card refund once it succeeded, the credit given,
	// and the amount that came back another way or through the customer's bank
	// in a dispute (domain.CreditNote.ReturnedByBank).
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
	// CreditValidDays is how many days the credit can be used after the
	// payment, or null when it never expires. Validity says it in a sentence;
	// on a paid top-up it gives the date the credit really expires.
	CreditValidDays *int   `json:"credit_valid_days"`
	Validity        string `json:"validity"`
}

// paidGrant is the credit a paid top-up gave.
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

// paidTopupGrant reads the credit a paid top-up gave, because that says when
// the credit expires; the invoice's line only says what was offered. It
// returns nil for any other invoice.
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
	// Quantity is the exact quantity as a decimal string: 1.5 GPU-hours is
	// "1.5", not 1.
	Quantity string `json:"quantity"`
	// UnitAmountDecimal is the exact price per unit in cents, so a price such
	// as $0.003 does not show as $0.00 (ADR-054).
	UnitAmountDecimal string `json:"unit_amount_decimal"`
	// MeterUnit is the meter's unit, so the page shows token prices per
	// million ("$3.00 / 1M tokens"), as the dashboard and the PDF do.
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

// resolveInvoice finds the invoice of the token in the URL, for every handler
// here. On false it has already answered the request, and the caller returns.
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
	// Never show a draft, except an unpaid top-up, whose page is where it is
	// paid.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.NotFound(w, r, "invoice")
		return domain.Invoice{}, false
	}
	// Put the invoice's mode on the request, because this public route has
	// none. Row-level security needs it: without it, the reads below would not
	// find a test invoice's lines.
	*r = *r.WithContext(postgres.WithLivemode(r.Context(), livemode))
	return inv, true
}

func (h *Handler) viewInvoice(w http.ResponseWriter, r *http.Request) {
	inv, ok := h.resolveInvoice(w, r)
	if !ok {
		return
	}

	// Read the lines for the invoice's own tenant, because the request has
	// none.
	_, items, err := h.invoices.GetWithLineItems(r.Context(), inv.TenantID, inv.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: list line items",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	// Take the customer's and the seller's details from where the PDF takes
	// them: the ones the invoice was issued with, or today's on an invoice
	// from before those were saved (ADR-109).
	//
	// Pass no credit-note reader. The notes are read below, where a failed
	// read is an error.
	bt, ci, _, _ := invoice.BuildPDFContext(r.Context(), h.customers, h.settings, nil, inv.TenantID, inv)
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
	// A top-up the customer started is reached from their cost page, which
	// shows no name, email or address (ADR-032). So its page shows none either
	// until it is paid.
	if inv.CustomerStarted && inv.Status != domain.InvoicePaid {
		billTo = viewBillTo{}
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
	// The logo and the support link are today's: they are not part of what was
	// issued.
	if h.settings != nil {
		if ts, err := h.settings.Get(r.Context(), inv.TenantID); err == nil {
			branding.LogoURL = ts.LogoURL
			branding.SupportURL = ts.SupportURL
		}
	}

	// Fail when the notes cannot be read. An empty list would say that the
	// invoice has none.
	notes, err := h.creditNotes.ListIssued(r.Context(), inv.TenantID, inv.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: list credit notes",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}

	// A top-up that is too old is still unpaid, but can no longer be paid. The
	// page says so in place of Pay.
	payable := payEnabled(inv)
	expired := payable && inv.TopupTooOld(clock.Now(r.Context()))
	owed := payable && !expired
	livemode, err := postgres.Livemode(r.Context())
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
	fromCredit := inv.AwaitingCredit()
	respond.JSON(w, http.StatusOK, HostedInvoicePayload{
		Invoice:              toViewInvoice(inv),
		LineItems:            toViewLineItems(items),
		BillTo:               billTo,
		Branding:             branding,
		CreditNotes:          toViewCreditNotes(notes),
		PayEnabled:           owed && online,
		Topup:                toViewTopup(inv, items, grant, time.Now()), // wall clock: whether the credit has expired yet, for display
		PayUnavailableReason: payUnavailableReason(owed, online, fromCredit, expired),
		// resolveInvoice pinned the row's livemode onto the request ctx.
		Livemode: livemode,
	})
}

// createCheckoutSession makes the Stripe page for what is left to pay on the
// invoice. The Pay button calls it. The amount already includes tax, so Stripe
// must not add its own (automatic_tax stays off).
func (h *Handler) createCheckoutSession(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	inv, ok := h.resolveInvoice(w, r)
	if !ok {
		return
	}
	if !payEnabled(inv) {
		// Answer 409. The page shows no Pay button here, but the request can
		// be sent without the page.
		respond.Error(w, r, http.StatusConflict, "not_payable",
			"invoice is not in a payable state")
		return
	}
	// Refuse a top-up that became too old after the page was opened.
	if inv.TopupTooOld(clock.Now(r.Context())) {
		respond.Error(w, r, http.StatusConflict, domain.TopupTooOldCode, "this offer has expired, so it can't be paid")
		return
	}
	online, err := h.onlinePaymentReady(r.Context(), inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: read Stripe connection", "error", err)
		respond.InternalError(w, r)
		return
	}
	if !online {
		// The seller has no working Stripe key for this mode. Answer 409 with
		// a reason the page can show, not a 502.
		respond.Error(w, r, http.StatusConflict, PayUnavailableOnline,
			"online payment is not set up for this invoice")
		return
	}

	successURL, cancelURL, err := h.checkoutReturnURLs(inv.PublicToken)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	// The token identifies the customer, so name them as the actor of the
	// audit row this writes (ADR-090).
	ctx := auth.WithCustomerActor(r.Context(), inv.CustomerID)
	sessionURL, err := h.stripe.CreateInvoicePaymentSession(ctx, inv.TenantID, inv, successURL, cancelURL)
	if err != nil {
		// Answer 409 when the payment cannot start because the invoice was
		// paid or voided meanwhile, or because another charge has not finished
		// (ADR-068). A 502 would invite another try, and that could charge the
		// customer twice.
		if errs.Code(err) == errs.CodeStripeNotConnected {
			// The seller disconnected Stripe after the check above. Answer as
			// that check does; this error's own sentence is for the operator.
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

	respond.JSON(w, http.StatusOK, CheckoutResponse{URL: sessionURL})
}

// CheckoutResponse is the answer of POST /v1/public/invoices/{token}/checkout:
// the Stripe page to send the customer to.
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

	// Build the PDF's data as for the emailed and the downloaded PDF.
	// BillingPeriodDisplay is set already, by Service.GetByPublicToken.
	bt, ci, cnInfos, err := invoice.BuildPDFContext(r.Context(), h.customers, h.settings, h.creditNotes, inv.TenantID, inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "hostedinvoice: pdf context",
			"invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}
	pdfBytes, err := invoice.RenderPDF(inv, items, bt, cnInfos, ci)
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

// checkoutReturnURLs returns where Stripe sends the customer after they pay or
// go back: this invoice's page. ?paid=1 lets the page say thank you before the
// webhook has marked the invoice paid. It is only a hint, never proof of a
// payment.
//
// It fails when baseURL is not a valid address, which the server checks at its
// start. Call it only after onlinePaymentReady, which refuses an empty one.
func (h *Handler) checkoutReturnURLs(token string) (successURL, cancelURL string, err error) {
	if successURL, err = weblink.Build(h.baseURL, url.Values{"paid": {"1"}}, "invoice", token); err != nil {
		return "", "", err
	}
	cancelURL, err = weblink.Build(h.baseURL, nil, "invoice", token)
	return successURL, cancelURL, err
}

// payEnabled reports whether the invoice can take a payment now: it is open
// for payment, something is due, and no charge is in progress. A usage invoice
// never can, because only credit pays it (PaidFromCreditOnly).
func payEnabled(inv domain.Invoice) bool {
	// Keep PaymentInFlight. While a payment's result is unknown, the checkout
	// refuses to start another, so a Pay button would only answer 409.
	return inv.OpenForPayment() &&
		inv.AmountDueCents > 0 &&
		!inv.PaymentInFlight() &&
		!inv.PaidFromCreditOnly()
}

// onlinePaymentReady reports whether the seller can take a card for this
// invoice: this server has an address for Stripe to send the customer back to,
// and the seller's Stripe key for the invoice's mode works. ctx must carry
// that mode (resolveInvoice).
func (h *Handler) onlinePaymentReady(ctx context.Context, inv domain.Invoice) (bool, error) {
	if h.baseURL == "" {
		h.noBaseWarned.Do(func() {
			slog.WarnContext(ctx, "HOSTED_INVOICE_BASE_URL NOT SET — a customer opened a hosted invoice page, and it offers no Pay button, because Stripe would have no page to send them back to. Set it to the hosted invoice page's address (e.g. https://billing.example.com) and restart.",
				"tenant_id", inv.TenantID)
		})
		return false, nil
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	state, err := h.stripeReady.KeyStateFor(ctx, inv.TenantID, livemode)
	return state == domain.StripeKeyConnected, err
}

// payUnavailableReason returns why an invoice that is owed cannot be paid
// online, or "" when it can or nothing is owed.
func payUnavailableReason(owed, online, fromCredit, expired bool) string {
	switch {
	case fromCredit:
		return PayUnavailablePaidFromCredit
	case expired:
		return PayUnavailableTopupTooOld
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
