package invoice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/api/timefilter"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CustomerGetter reads a customer and their billing profile, for the PDF and
// for emails.
type CustomerGetter interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// CreditNoteLaneCap is how many credit notes the timeline reads, which is the
// most the credit-note store gives at once. The list has no total, so with
// this many the timeline says that there may be more (truncated). What
// implements CreditNoteLister must ask for exactly this many.
const CreditNoteLaneCap = 100

// CreditNoteLister reads an invoice's credit notes for the timeline, at most
// CreditNoteLaneCap.
type CreditNoteLister interface {
	List(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// IssuedCreditNoteLister reads all issued credit notes of an invoice, for its
// PDF. It has no limit, because the PDF must print every note that changed
// what the customer owes.
type IssuedCreditNoteLister interface {
	ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// PaymentCharger charges an invoice when an operator or an API caller asks for
// it.
//
// A charge is two calls: create the payment, then confirm it once the invoice
// names it (ADR-137). Only because of that order may another charge start when
// a hold has ended. A payment provider that charges in one call, or whose
// charge cannot be canceled, needs its own rule for when a hold ends.
type PaymentCharger interface {
	// ChargeInvoiceNow charges the invoice, and records the attempt as
	// charge_now and not auto_charge. hold is the charge hold from the
	// caller's claim (ADR-127). It is checked again right before the charge,
	// which does not run without it.
	ChargeInvoiceNow(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error)
}

// PaymentSetupGetter reads which card a customer has on file.
type PaymentSetupGetter interface {
	GetPaymentSetup(ctx context.Context, tenantID, customerID string) (domain.CustomerPaymentSetup, error)
}

// AuditStampFetcher reads the audit rows of one invoice or credit note. The
// timeline takes from them who did each step of the invoice, who issued a
// credit note, and why its refund failed. It matches them by action and
// metadata, never by time. The server implements it with audit.Logger.Query.
type AuditStampFetcher interface {
	ListByResource(ctx context.Context, tenantID, resourceType, resourceID string) ([]domain.AuditEntry, error)
}

// SubscriptionLabeler returns the name of an invoice's subscription, for the
// link on the timeline (ADR-128). It returns errs.ErrNotFound when the
// subscription is gone, and then there is no link.
type SubscriptionLabeler interface {
	SubscriptionLabel(ctx context.Context, tenantID, subscriptionID string) (string, error)
}

// Collector collects one finalized invoice now: a usage invoice from credit,
// any other from the saved card. When no card pays it, the customer is emailed
// the invoice. A nil asOf means the time on ctx. *billing.Engine implements
// it, with the same code as the automatic charge.
type Collector interface {
	CollectInvoice(ctx context.Context, tenantID, invoiceID string, asOf *time.Time)
}

// CollectionStopper stops an invoice from being paid at Stripe.
// *payment.Stripe implements it.
//
// ExpireCheckoutSessions expires the invoice's open Checkout sessions.
// StopCollection does that, and then cancels the PaymentIntent. Stripe refuses
// to cancel one that belongs to a Checkout session, which is why the session
// must expire.
type CollectionStopper interface {
	StopCollection(ctx context.Context, tenantID string, inv domain.Invoice)
	ExpireCheckoutSessions(ctx context.Context, tenantID string, inv domain.Invoice)
}

// EmailSender queues the emails about an invoice. ctx must carry the mode.
type EmailSender interface {
	SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff, paidFromCredit bool) error
	// SendTopupOffer sends the link of an unpaid top-up ("Buy prepaid
	// credit"). pay is what the customer pays, and credit what they get.
	SendTopupOffer(ctx context.Context, tenantID, invoiceID, to string, cc []string, customerName string, pay domain.TopupPay, credit domain.TopupCredit, currency, publicToken string) error
}

// EmailEventLister reads the emails about an invoice, for the timeline. An
// email names its invoice by the number, or by the ID for a top-up that has no
// number yet. *email.OutboxStore implements it.
type EmailEventLister interface {
	ListByInvoice(ctx context.Context, tenantID, invoiceID, invoiceNumber string) ([]domain.CustomerEmail, error)
}

// TopupGrantReader reads the credit that a paid top-up gave: the amount, and
// when it expires (nil for never). found is false when it gave none.
// *credit.PostgresStore implements it.
type TopupGrantReader interface {
	TopupGrant(ctx context.Context, tenantID, invoiceID string) (amountCents int64, expiresAt *time.Time, found bool, err error)
}

type Handler struct {
	svc            *Service
	customers      CustomerGetter
	settings       SettingsReader
	creditNotes    CreditNoteLister
	pdfCreditNotes IssuedCreditNoteLister
	charger        PaymentCharger
	paymentSetups  PaymentSetupGetter
	emailEvents    EmailEventLister
	topupGrants    TopupGrantReader
	emailSender    EmailSender
	auditLogger    auditWriter
	auditStamps    AuditStampFetcher
	subscriptions  SubscriptionLabeler
	collector      Collector
	// emailConfigured is true when this server can send email (SMTP_HOST is
	// set). Emails are queued, so without SMTP one would fail later where the
	// operator does not see it. So sending is refused at once. The zero value
	// refuses.
	emailConfigured bool
}

// auditWriter writes an audit row. *audit.Logger implements it.
type auditWriter interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

// HandlerDeps is what the handler uses beside the invoice service.
type HandlerDeps struct {
	CreditNotes CreditNoteLister
	// IssuedCreditNotes are printed on the invoice PDF.
	IssuedCreditNotes IssuedCreditNoteLister
	Charger           PaymentCharger
	PaymentSetups     PaymentSetupGetter
	// For the timeline: the emails sent, who did what (ADR-104), and the name
	// of the subscription (ADR-128).
	EmailEvents   EmailEventLister
	AuditStamps   AuditStampFetcher
	Subscriptions SubscriptionLabeler
	// TopupGrants reads the credit that a paid top-up gave.
	TopupGrants TopupGrantReader
}

func NewHandler(svc *Service, customers CustomerGetter, settings SettingsReader, deps HandlerDeps) *Handler {
	return &Handler{
		svc:            svc,
		customers:      customers,
		settings:       settings,
		creditNotes:    deps.CreditNotes,
		pdfCreditNotes: deps.IssuedCreditNotes,
		charger:        deps.Charger,
		paymentSetups:  deps.PaymentSetups,
		emailEvents:    deps.EmailEvents,
		auditStamps:    deps.AuditStamps,
		subscriptions:  deps.Subscriptions,
		topupGrants:    deps.TopupGrants,
	}
}

// SetEmailSender sets what queues the invoice emails.
func (h *Handler) SetEmailSender(sender EmailSender) {
	h.emailSender = sender
}

// SetEmailConfigured says whether this server can send email. When it cannot,
// sending an invoice answers 409 email_not_configured.
func (h *Handler) SetEmailConfigured(configured bool) { h.emailConfigured = configured }

// SetCollector sets what collects an invoice right after it is finalized.
func (h *Handler) SetCollector(c Collector) { h.collector = c }

// SetAuditLogger sets the audit logger.
func (h *Handler) SetAuditLogger(l auditWriter) { h.auditLogger = l }

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/{id}", h.get)
	r.Get("/{id}/pdf", h.downloadPDF)
	r.Post("/{id}/finalize", h.finalize)
	r.Post("/{id}/void", h.void)
	r.Post("/{id}/send", h.sendEmail)
	r.Post("/{id}/collect", h.collectPayment)
	r.Post("/{id}/rotate-public-token", h.rotatePublicToken)
	r.Post("/{id}/record-payment", h.recordOfflinePayment)
	r.Get("/{id}/payment-timeline", h.paymentTimeline)
	r.Get("/{id}/disputes", h.listDisputes)
	r.Get("/{id}/stripe-refunds", h.listStripeRefunds)
	r.Post("/{id}/stripe-refunds/{stripe_refund_id}/dismiss", h.dismissStripeRefund)
	return r
}

// currencyUnavailable answers 503 to a create whose currency could not be
// read. The client can send it again.
func currencyUnavailable(w http.ResponseWriter, r *http.Request, tenantID, customerID string, err error) {
	slog.ErrorContext(r.Context(), "invoice create: could not read the currency to use; refusing rather than guessing",
		"tenant_id", tenantID, "customer_id", customerID, "error", err)
	respond.Error(w, r, http.StatusServiceUnavailable, "currency_unavailable",
		"could not load the customer's billing currency — please retry")
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	// Create works out the currency. When it cannot be read, the request fails
	// and is sent again. A guess would make an invoice in the wrong currency,
	// which nobody would notice.
	inv, err := h.svc.Create(r.Context(), tenantID, input)
	if errors.Is(err, ErrCurrencyUnavailable) {
		currencyUnavailable(w, r, tenantID, input.CustomerID, err)
		return
	}
	// When Postgres stopped the transaction, answer 409 concurrent_change,
	// which is not stored for the idempotency key. Nothing was committed, so
	// the same request can be sent again with its key (ADR-136).
	if err != nil {
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "invoice")
		return
	}

	respond.JSON(w, http.StatusCreated, inv)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// ids, separated by commas, lets a page such as Credit notes read exactly
	// the invoices of its own rows.
	var ids []string
	if raw := strings.TrimSpace(r.URL.Query().Get("ids")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}

	// Refuse a date that cannot be read (api/timefilter). Ignoring it would
	// return a list without the filter.
	createdFrom, createdTo, err := timefilter.ParseRange(r, "from", "to")
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	// Refuse an unknown sort key or direction with a 422 that names the
	// allowed ones.
	if err := invoiceSort.Validate(r.URL.Query().Get("sort"), r.URL.Query().Get("dir")); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	status, ok := respond.ParseFilter(w, r, "status", domain.InvoiceDraft, domain.InvoiceFinalized,
		domain.InvoicePaid, domain.InvoiceVoided, domain.InvoiceUncollectible)
	if !ok {
		return
	}
	paymentStatus, ok := respond.ParseFilter(w, r, "payment_status", domain.PaymentPending,
		domain.PaymentSucceeded, domain.PaymentFailed, domain.PaymentUnknown)
	if !ok {
		return
	}

	attention, ok := respond.ParseFilter(w, r, "attention", AttentionDisputeOpen, AttentionOutsideReturnUnrecorded, AttentionPaymentToRefund)
	if !ok {
		return
	}

	filter := ListFilter{
		Attention:      attention,
		TenantID:       tenantID,
		CustomerID:     r.URL.Query().Get("customer_id"),
		SubscriptionID: r.URL.Query().Get("subscription_id"),
		Status:         string(status),
		PaymentStatus:  string(paymentStatus),
		Search:         strings.TrimSpace(r.URL.Query().Get("search")),
		CreatedFrom:    createdFrom,
		CreatedTo:      createdTo,
		Overdue:        r.URL.Query().Get("overdue") == "true",
		IDs:            ids,
		Limit:          page.Limit,
		Offset:         page.Offset,
		// Validated above against invoiceSort.
		Sort:    r.URL.Query().Get("sort"),
		SortDir: r.URL.Query().Get("dir"),
	}
	invoices, total, err := h.svc.List(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list invoices", "error", err)
		return
	}
	if invoices == nil {
		invoices = []domain.Invoice{}
	}

	respond.List(w, invoices, total)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, items, err := h.svc.GetWithLineItems(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get invoice", "error", err)
		return
	}
	if items == nil {
		items = []domain.InvoiceLineItem{}
	}
	resp := map[string]any{"invoice": inv, "line_items": items}
	// Show the credit that was given, not the line, which is only the offer.
	// The line of an older top-up does not say how long the credit is valid,
	// though the credit may expire.
	if inv.IsPaidTopup() {
		cents, expires, found, err := h.topupGrants.TopupGrant(r.Context(), tenantID, inv.ID)
		if err != nil {
			respond.InternalError(w, r)
			slog.ErrorContext(r.Context(), "get invoice: read the top-up's grant", "invoice_id", inv.ID, "error", err)
			return
		}
		if found {
			resp["credit_grant"] = CreditGrant{CreditCents: cents, ExpiresAt: expires}
		}
	}
	respond.JSON(w, http.StatusOK, resp)
}

// CreditGrant is the credit that a paid top-up gave, as GET /v1/invoices/{id}
// returns it (credit_grant). expires_at is null when it never expires.
type CreditGrant struct {
	CreditCents int64      `json:"credit_cents"`
	ExpiresAt   *time.Time `json:"expires_at"`
}

func (h *Handler) finalize(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Finalize(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	// Finalizing sends no email itself. CollectInvoice emails the invoice when
	// no card pays it. A customer whose card is charged gets a receipt
	// instead.

	// Collect the invoice now. Finalize has queued it already, so if the
	// process stops here, the next billing run collects it. It uses the
	// request's time, so an email it queues has the same time as the invoice
	// (ADR-104).
	h.collector.CollectInvoice(r.Context(), tenantID, inv.ID, nil)
	// Return the invoice as it is after that.
	if collected, err := h.svc.Get(r.Context(), tenantID, inv.ID); err == nil {
		inv = collected
	} else {
		slog.WarnContext(r.Context(), "reload after collect failed; responding with the finalized invoice",
			"invoice_id", inv.ID, "error", err)
	}

	respond.JSON(w, http.StatusOK, inv)
}

func (h *Handler) void(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Void(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	respond.JSON(w, http.StatusOK, inv)
}

// RecordPaymentInput is the POST /v1/invoices/{id}/record-payment body.
type RecordPaymentInput struct {
	Note string `json:"note"`
}

// recordOfflinePayment marks an invoice as paid by money that did not come
// through Stripe (Service.RecordOfflinePayment). It records the full amount
// due; a partial payment is not possible. paid_at is the request's time.
func (h *Handler) recordOfflinePayment(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input RecordPaymentInput
	if !respond.DecodeStrict(w, r, &input, respond.EmptyBodyOK) {
		return
	}

	inv, err := h.svc.RecordOfflinePayment(r.Context(), tenantID, id, input.Note)
	if err != nil {
		// Nothing is committed when Postgres stops the transaction, so the
		// client may send the request again (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "invoice")
		return
	}

	respond.JSON(w, http.StatusOK, inv)
}

// rotatePublicToken gives the hosted invoice page a new link, for when the old
// one reached someone it should not have. The old link stops working. A draft
// answers 422, because it has no page, except an unpaid top-up.
func (h *Handler) rotatePublicToken(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	// An unpaid top-up has a link from the start.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.Error(w, r, http.StatusUnprocessableEntity, "invalid_state",
			"draft invoices do not have a public token — finalize first")
		return
	}

	previousToken := inv.PublicToken
	token := GeneratePublicToken()
	if err := h.svc.SetPublicToken(r.Context(), tenantID, id, token); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	inv.PublicToken = token

	// Do not put the token on the audit row: whoever reads the log could open
	// the page with it.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRotate, "invoice", inv.ID, inv.InvoiceNumber, map[string]any{
		"invoice_number":           inv.InvoiceNumber,
		"customer_id":              inv.CustomerID,
		"field":                    "public_token",
		"previous_token_was_unset": previousToken == "",
	})

	respond.JSON(w, http.StatusOK, inv)
}

// SendEmailInput is the POST /v1/invoices/{id}/send body.
type SendEmailInput struct {
	Email string `json:"email"`
	// AdditionalEmails is who gets a copy of this email (ADR-082). Absent, it
	// is the customer's stored additional_emails; an empty list means nobody.
	AdditionalEmails *[]string `json:"additional_emails,omitempty"`
}

func (h *Handler) sendEmail(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var body SendEmailInput
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	if body.Email == "" {
		respond.ValidationField(w, r, "email", "email is required")
		return
	}
	// The address gets the same check as a customer's stored email.
	to, err := domain.ValidateEmail("email", body.Email)
	if err != nil {
		respond.FromError(w, r, err, "invoice_email")
		return
	}

	inv, items, err := h.svc.GetWithLineItems(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	// A refusal answers 409, and a PDF that cannot be made 500.
	if err := h.emailInvoice(r.Context(), tenantID, inv, items, to, body.AdditionalEmails, ""); err != nil {
		if errors.Is(err, errInvoicePDF) {
			respond.InternalError(w, r)
			return
		}
		// Errors from the outbox must not reach the operator as they are
		// (ADR-026).
		respond.FromError(w, r, err, "invoice_email")
		return
	}

	respond.JSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

// resolveSendCC returns who gets a copy of an email that an operator sends
// (ADR-082). With a nil override it is the customer's stored
// additional_emails. Otherwise it is the override, empty or not, after a
// check.
func resolveSendCC(ctx context.Context, customers CustomerGetter, tenantID, customerID, to string, override *[]string) ([]string, error) {
	if override != nil {
		return domain.NormalizeAdditionalEmails(*override, to)
	}
	cust, err := customers.Get(ctx, tenantID, customerID)
	if err != nil {
		// Without the stored list the email would leave out people who should
		// get it, and nobody would know. Fail, and the operator sends it
		// again.
		return nil, fmt.Errorf("resolve customer additional emails: %w", err)
	}
	// Leave out the address that the email goes to.
	kept := cust.AdditionalEmails[:0:0]
	for _, a := range cust.AdditionalEmails {
		if !strings.EqualFold(a, strings.TrimSpace(to)) {
			kept = append(kept, a)
		}
	}
	return kept, nil
}

// listStripeRefunds returns the refunds made in Stripe outside Hardcount on
// the invoice's payments (ADR-134), the oldest first: recorded as a credit
// note, flagged, or neither.
func (h *Handler) listStripeRefunds(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	refunds, err := h.svc.ListInvoiceStripeRefunds(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "list invoice refunds made in Stripe", "invoice_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}
	respond.List(w, respond.Window(refunds, page), len(refunds))
}

// DismissStripeRefundRequest is the body of
// POST /v1/invoices/{id}/stripe-refunds/{stripe_refund_id}/dismiss.
type DismissStripeRefundRequest struct {
	Note string `json:"note"`
}

// dismissStripeRefund records that the operator dealt with a flagged refund
// outside Hardcount, with their note (ADR-134). The audit row is written in
// the same transaction.
func (h *Handler) dismissStripeRefund(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	refundID := chi.URLParam(r, "stripe_refund_id")
	var body DismissStripeRefundRequest
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	row, err := h.svc.DismissStripeRefund(r.Context(), tenantID, id, refundID, body.Note)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "stripe_refund")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "stripe_refund")
		return
	}
	respond.JSON(w, http.StatusOK, row)
}

// listDisputes returns the disputes on the invoice's payments, the oldest
// first.
func (h *Handler) listDisputes(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// An invoice has few disputes, so read them all and cut the page here.
	disputes, err := h.svc.ListInvoiceDisputes(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "list invoice disputes", "invoice_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}
	respond.List(w, respond.Window(disputes, page), len(disputes))
}

func (h *Handler) downloadPDF(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, items, err := h.svc.GetWithLineItems(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	if err := DocumentRefusal(inv); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	bt, ci, cnInfos, err := BuildPDFContext(r.Context(), h.customers, h.settings, h.pdfCreditNotes, tenantID, inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "invoice pdf context", "invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}
	pdfBytes, err := RenderPDF(inv, items, bt, cnInfos, ci)
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=\""+inv.InvoiceNumber+".pdf\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

// DocumentRefusal says why the invoice has no PDF, or returns nil. A top-up
// that was not paid, or was withdrawn, has no number and is not a bill.
func DocumentRefusal(inv domain.Invoice) error {
	if inv.BillingReason == domain.BillingReasonTopup && (inv.Status == domain.InvoiceDraft || inv.Status == domain.InvoiceVoided) {
		return errs.InvalidState("A top-up has no document until it is paid.")
	}
	return nil
}
