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

// CustomerGetter resolves customer IDs to names and billing profiles for PDF rendering.
type CustomerGetter interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// CreditNoteLaneCap is how many credit notes the timeline's CN lane
// fetches — the creditnote store's hard clamp. The lister interface
// carries no total, so the handler discloses `truncated` when a fetch
// comes back AT the cap (it can't know what fell off, only that
// something may have). The adapter must request exactly this many;
// requesting fewer would trip the disclosure early, more gets clamped
// silently.
const CreditNoteLaneCap = 100

// CreditNoteLister fetches credit notes for an invoice, at most
// CreditNoteLaneCap of them, for the Activity timeline.
type CreditNoteLister interface {
	List(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// IssuedCreditNoteLister reads every issued credit note on an invoice, with
// no page limit, for the invoice PDF. It is kept apart from the timeline's
// capped CreditNoteLister: the PDF is a customer document and must print
// every note that changed what the invoice asks for.
type IssuedCreditNoteLister interface {
	ListIssued(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error)
}

// PaymentCharger creates a Stripe PaymentIntent for a finalized invoice on
// an operator's or API caller's request (Collect payment, "Charge now").
//
// A charge is two calls: create, then confirm once the invoice names the
// payment (ADR-137). An ended hold is free only because of that order: a
// provider that charges in one call, or whose charge cannot be canceled,
// needs its own rule for when a hold ends.
type PaymentCharger interface {
	// ChargeInvoiceNow records its attempt as charge_now, not auto_charge.
	// hold is the charge hold the caller's claim returned (ADR-127): the
	// charge re-checks it right before sending and sends nothing without it.
	ChargeInvoiceNow(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error)
}

// PaymentSetupGetter checks if a customer has a payment method ready.
type PaymentSetupGetter interface {
	GetPaymentSetup(ctx context.Context, tenantID, customerID string) (domain.CustomerPaymentSetup, error)
}

// AuditStampFetcher returns the audit entries for one resource — the
// wall-clock record of its operator/engine transitions, and who made
// each one. The timeline uses it as READ-TIME enrichment:
//
//   - the invoice's own rows (resource "invoice") give its lifecycle rows
//     their actor (ADR-128 rule 4): lifecycle rows are derived from invoice
//     state columns, so their actor lives only in the audit log;
//   - a credit note's rows (resource "credit_note") give its issue actor
//     and a failed refund's provider reason.
//
// Exact keys only (action + the frozen-vocabulary metadata
// discriminator), never a time-window match. Consumer-defined; backed by
// audit.Logger.Query.
type AuditStampFetcher interface {
	ListByResource(ctx context.Context, tenantID, resourceType, resourceID string) ([]domain.AuditEntry, error)
}

// SubscriptionLabeler names an invoice's subscription for the link on its
// activity rows (ADR-128 rule 8). errs.ErrNotFound when it no longer
// exists, in which case no link is drawn.
type SubscriptionLabeler interface {
	SubscriptionLabel(ctx context.Context, tenantID, subscriptionID string) (string, error)
}

// Collector collects one finalized invoice now: credit for a usage invoice,
// the saved card for any other, or the invoice email when no card pays it.
// Satisfied by the billing engine's CollectInvoice, which is the same
// collector the auto-charge sweep runs. Declared here so the invoice package
// doesn't import billing. A nil asOf means the instant bound on ctx.
type Collector interface {
	CollectInvoice(ctx context.Context, tenantID, invoiceID string, asOf *time.Time)
}

// CollectionStopper stops an invoice from being paid at Stripe. Satisfied by
// *payment.Stripe.
//
// StopCollection is a void's: expire any live Checkout session, then cancel
// the PaymentIntent if Stripe allows it (it refuses for Checkout-owned PIs —
// the session expiry is what stops those). Every void runs it from
// Service.AfterVoid.
//
// ExpireCheckoutSessions is the same session expiry, without the
// PaymentIntent cancel. Service.RecordOfflinePayment runs it.
type CollectionStopper interface {
	StopCollection(ctx context.Context, tenantID string, inv domain.Invoice)
	ExpireCheckoutSessions(ctx context.Context, tenantID string, inv domain.Invoice)
}

// EmailSender sends invoice-related emails. ctx must carry livemode
// (set by auth middleware) so the underlying enqueue / brand lookup
// stamps the right tenant_settings + email_outbox row.
type EmailSender interface {
	SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff, paidFromCredit bool) error
	// SendTopupOffer sends an unpaid top-up's link: "Buy prepaid credit".
	// pay is what the customer pays, credit what they get.
	SendTopupOffer(ctx context.Context, tenantID, invoiceID, to string, cc []string, customerName string, pay domain.TopupPay, credit domain.TopupCredit, currency, publicToken string) error
}

// EmailEventLister surfaces customer-notification email rows
// (queued/dispatched/failed) tied to an invoice for the timeline.
// Without this, operators have no signal that the customer was
// notified — the no-PM finalize email goes out asynchronously and
// the only trace is the email_outbox row. Satisfied by
// email.OutboxStore.ListByInvoice. An email names the invoice by its number,
// or by its id when it has none (an unpaid top-up's offer).
type EmailEventLister interface {
	ListByInvoice(ctx context.Context, tenantID, invoiceID, invoiceNumber string) ([]EmailEventRow, error)
}

// TopupGrantReader reads the credit a paid top-up granted, for its "Credit
// added" row: the amount and the expiry (nil: never); found is false when it
// granted none. Satisfied by credit.PostgresStore.TopupGrant.
type TopupGrantReader interface {
	TopupGrant(ctx context.Context, tenantID, invoiceID string) (amountCents int64, expiresAt *time.Time, found bool, err error)
}

// EmailEventRow is the timeline-friendly view of an email_outbox row.
// Trimmed to the fields the timeline renderer needs.
type EmailEventRow struct {
	// ID is the outbox row id — the timeline's stable per-row key
	// (same-instant rows made composite timestamp keys collide).
	ID        string
	EmailType string
	Status    string // pending / dispatched / failed / skipped
	To        string // resolved from payload
	// Trigger names why the row was enqueued (payload trigger), for
	// types where two visually-identical rows can share one invoice: a
	// card-update email sent before migration 00274 (finalize_no_pm /
	// auto_charge_retry_no_pm / operator_resend). Empty for other rows.
	Trigger string
	// EffectiveAt is the row's date: the instant the email's action decided
	// (ADR-104).
	EffectiveAt time.Time
	// SendFailure classifies a failed row's error into one the activity
	// line can name in plain words (activity.SendFailure*); empty when the
	// row did not fail or its error has no plain-words name. The raw error
	// is not carried here, so it never reaches the screen.
	SendFailure string
	// SkipReason is the state the invoice reached that made the dispatcher
	// skip a queued email (email_outbox.skip_reason): paid, voided,
	// uncollectible or gone. Empty for rows not skipped, and for rows
	// skipped before the reason was recorded.
	SkipReason string
	// CreditNoteNumber is the credit note a credit-note email sent (payload
	// credit_note_number); empty for other types.
	CreditNoteNumber string
}

type Handler struct {
	svc            *Service
	customers      CustomerGetter
	settings       TenantSettingsReader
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
	// emailConfigured is whether this server can send email (SMTP_HOST set).
	// Sends are queued, so a queued email on a server with no SMTP fails
	// later, out of the operator's sight. The send and resend actions refuse
	// up front instead. Zero value refuses: a missing wire-up never claims
	// "sent".
	emailConfigured bool
}

// auditWriter is the narrow audit-write interface the invoice handler uses.
// *audit.Logger satisfies it; declared as an interface (vs the concrete
// logger) so the handler's audit rows — action, label, metadata — are
// unit-testable with a capturing fake.
type auditWriter interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

type HandlerDeps struct {
	CreditNotes CreditNoteLister
	// IssuedCreditNotes feeds the invoice PDF (download and email).
	IssuedCreditNotes IssuedCreditNoteLister
	Charger           PaymentCharger
	PaymentSetups     PaymentSetupGetter
}

func NewHandler(svc *Service, customers CustomerGetter, settings TenantSettingsReader, deps HandlerDeps) *Handler {
	return &Handler{
		svc:            svc,
		customers:      customers,
		settings:       settings,
		creditNotes:    deps.CreditNotes,
		pdfCreditNotes: deps.IssuedCreditNotes,
		charger:        deps.Charger,
		paymentSetups:  deps.PaymentSetups,
	}
}

// SetEmailSender configures email sending for invoice notifications.
func (h *Handler) SetEmailSender(sender EmailSender) {
	h.emailSender = sender
}

// SetEmailConfigured records whether this server can send email
// (email.Sender.IsConfigured at boot). Without it, send answers 409
// email_not_configured.
func (h *Handler) SetEmailConfigured(configured bool) { h.emailConfigured = configured }

// SetAuditStamps wires the timeline's audit enrichment (ADR-104, ADR-128).
func (h *Handler) SetAuditStamps(f AuditStampFetcher) { h.auditStamps = f }

// SetSubscriptionLabeler wires the subscription name the timeline links to
// (ADR-128).
func (h *Handler) SetSubscriptionLabeler(l SubscriptionLabeler) { h.subscriptions = l }

// SetCollector wires the collector finalize calls right after its commit.
func (h *Handler) SetCollector(c Collector) { h.collector = c }

// SetEmailEvents wires the email_outbox lister used by the timeline
// to surface customer-notification events.
func (h *Handler) SetEmailEvents(lister EmailEventLister) {
	h.emailEvents = lister
}

// SetTopupGrants wires the read of a paid top-up's grant, for its "Credit
// added" row.
func (h *Handler) SetTopupGrants(r TopupGrantReader) {
	h.topupGrants = r
}

// SetAuditLogger configures audit logging for financial operations.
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
	// Stripe-parity offline-payment recovery. Lets the operator mark
	// an unpaid (or uncollectible) invoice as paid without going
	// through a PaymentIntent — for cheque, wire, cash, or any
	// out-of-band collection. Stripe's equivalent is the
	// paid_out_of_band=true flag on POST /v1/invoices/{id}/pay.
	r.Post("/{id}/record-payment", h.recordOfflinePayment)
	r.Get("/{id}/payment-timeline", h.paymentTimeline)
	r.Get("/{id}/disputes", h.listDisputes)
	r.Get("/{id}/stripe-refunds", h.listStripeRefunds)
	r.Post("/{id}/stripe-refunds/{stripe_refund_id}/dismiss", h.dismissStripeRefund)
	return r
}

// currencyUnavailable answers a create whose currency could not be read: a
// retryable 503, never a guessed currency.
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

	// The currency is resolved in Service.Create (ADR-100, ADR-129): an
	// explicit one must agree with the customer's billing profile and live
	// subscriptions (409 customer_currency_conflict); an empty one takes the
	// profile's, then the subscriptions' plan currency, then the workspace
	// default. A read that errors stops the request: guessing minted, during
	// a database blip, a USD invoice for a EUR customer — a wrong invoice
	// nobody notices, where a failed request is retried.
	inv, err := h.svc.Create(r.Context(), tenantID, input)
	if errors.Is(err, ErrCurrencyUnavailable) {
		currencyUnavailable(w, r, tenantID, input.CustomerID, err)
		return
	}
	// A lost lock wait or deadlock answers 409 concurrent_change, which the
	// idempotency layer does not store: nothing commits before the store's one
	// transaction, which takes the invoice number inside it (#1681), so a
	// resend with the same key runs once (ADR-136).
	if err != nil {
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "invoice")
		return
	}

	respond.JSON(w, r, http.StatusCreated, inv)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// `ids` filter (comma-separated) lets CreditNotes-and-similar
	// pages fetch the exact invoices their primary rows reference,
	// avoiding the "list-then-client-side-join" pagination bug.
	var ids []string
	if raw := strings.TrimSpace(r.URL.Query().Get("ids")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}

	// Shared ?from / ?to contract (api/timefilter): RFC3339 instants
	// or bare YYYY-MM-DD, inclusive both ends. Malformed input is a
	// loud 400 — silently ignoring it would return an unfiltered list
	// that lies about what the operator asked for.
	createdFrom, createdTo, err := timefilter.ParseRange(r, "from", "to")
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	// ?sort and ?dir are a closed set (invoiceSort): anything else is a 422
	// naming the allowed values, not the default order without a word.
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

	respond.List(w, r, invoices, total)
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
	// A paid top-up's credit is the grant it funded: its line is only the
	// offer, and a top-up from before credit_valid_days has no validity on
	// its line while its grant may expire.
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
	respond.JSON(w, r, http.StatusOK, resp)
}

// CreditGrant is the credit a paid top-up granted, as GET
// /v1/invoices/{id} returns it (credit_grant): the amount and when
// it expires (null: never).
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

	// service.Finalize's transaction queued invoice.finalized (the store) and
	// wrote the finalize audit row (logFinalized).

	// Finalize emails nothing itself. The collector below emails the invoice
	// once when no card pays it: a usage invoice, which credit pays, or a
	// customer with no card. A customer whose card is charged gets the payment
	// receipt (from the Stripe webhook), as in Stripe's charge_automatically
	// model. Operators can still send it explicitly via POST /{id}/send.

	// Collect now through the billing engine's one collector: credit for a
	// usage invoice, the card for an operator's invoice, or the invoice email.
	// The finalize write already queued the invoice, so if the process dies
	// mid-call the auto-charge sweep collects it on its next tick. It runs on
	// the request's instant, so the invoice email it may enqueue carries the
	// invoice's billing anchor (ADR-104).
	h.collector.CollectInvoice(r.Context(), tenantID, inv.ID, nil)
	// Respond with the post-collection state (paid, failed, or still
	// queued), as the caller saw it before collection moved here.
	if collected, err := h.svc.Get(r.Context(), tenantID, inv.ID); err == nil {
		inv = collected
	} else {
		slog.WarnContext(r.Context(), "reload after collect failed; responding with the finalized invoice",
			"invoice_id", inv.ID, "error", err)
	}

	respond.JSON(w, r, http.StatusOK, inv)
}

func (h *Handler) void(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	// Service.Void is the whole void: the status flip, the credit reversal,
	// the audit row and invoice.voided in one transaction, then AfterVoid's
	// legs (stop collection at Stripe, tax reversal),
	// the same for every void path.
	inv, err := h.svc.Void(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	respond.JSON(w, r, http.StatusOK, inv)
}

// RecordPaymentInput is the POST /v1/invoices/{id}/record-payment body.
type RecordPaymentInput struct {
	Note string `json:"note"`
}

// recordOfflinePayment flips an unpaid (or uncollectible) invoice to
// paid based on operator-recorded out-of-band collection (cheque,
// wire, cash). Stripe-parity: their paid_out_of_band=true flag on
// POST /v1/invoices/{id}/pay surfaces the same recovery path.
//
// Body shape: { "note": "Cheque #1234" } — single optional string.
// Amount is implicit (full amount_due); partial payments deferred to
// when a customer asks. paid_at is the request's time.
//
// The service expires the invoice's open Checkout page after the commit.
func (h *Handler) recordOfflinePayment(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input RecordPaymentInput
	if !respond.DecodeStrict(w, r, &input, respond.EmptyBodyOK) {
		return
	}

	inv, err := h.svc.RecordOfflinePayment(r.Context(), tenantID, id, input.Note)
	if err != nil {
		// Nothing commits before the paid flip, so a payment that lost a
		// deadlock or a lock wait may be sent again (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "invoice")
		return
	}

	respond.JSON(w, r, http.StatusOK, inv)
}

// rotatePublicToken mints a fresh hosted-invoice-URL token for an invoice,
// invalidating the previous one. Defensive rotation for the case where the
// public URL is ever shared where it shouldn't be (accidentally cc'd on a
// wider thread, pasted into a ticketing system, scraped from an email
// archive leak). A draft answers 422, unless it is an unpaid top-up, which
// has its token from create. SetPublicToken's guard is the same rule.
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
	// An unpaid top-up has its link from create, and a leaked one must be
	// rotatable.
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

	// Audit the rotation but NOT the token values themselves —
	// plaintext tokens in the audit log would turn the log into an
	// attractive target for credential harvesting. Record only that
	// a rotation happened.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRotate, "invoice", inv.ID, inv.InvoiceNumber, map[string]any{
		"invoice_number":           inv.InvoiceNumber,
		"customer_id":              inv.CustomerID,
		"field":                    "public_token",
		"previous_token_was_unset": previousToken == "",
	})

	respond.JSON(w, r, http.StatusOK, inv)
}

// SendEmailInput is the POST /v1/invoices/{id}/send body.
type SendEmailInput struct {
	Email string `json:"email"`
	// AdditionalEmails overrides the CC list for THIS send
	// (ADR-082): absent → the customer's stored additional_emails;
	// explicit [] → primary only; explicit list → validated exact
	// override. Legacy {email}-only bodies therefore now CC the
	// stored list — the Orb-parity default.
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
	// The To address gets the same check as a customer's stored email.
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
	// The body is shared with the collector's automatic invoice email
	// (emailInvoice): the refusals answer 409, a PDF render failure 500.
	if err := h.emailInvoice(r.Context(), tenantID, inv, items, to, body.AdditionalEmails, ""); err != nil {
		if errors.Is(err, errInvoicePDF) {
			respond.InternalError(w, r)
			return
		}
		// Sanitize at the boundary — SMTP errors / outbox-store errors
		// would otherwise leak to the operator toast. ADR-026.
		respond.FromError(w, r, err, "invoice_email")
		return
	}

	respond.JSON(w, r, http.StatusOK, map[string]string{"status": "sent"})
}

// resolveSendCC resolves the CC list for an operator-initiated document
// send (ADR-082 tri-state): nil override → the customer's stored
// additional_emails; explicit list (incl. empty) → validated exact
// override against the To address. Exported to the creditnote handler's
// twin via the shared domain.NormalizeAdditionalEmails; kept here as a
// helper because both send handlers in this package family need it.
func resolveSendCC(ctx context.Context, customers CustomerGetter, tenantID, customerID, to string, override *[]string) ([]string, error) {
	if override != nil {
		return domain.NormalizeAdditionalEmails(*override, to)
	}
	cust, err := customers.Get(ctx, tenantID, customerID)
	if err != nil {
		// The stored list is a default, not a hard dependency — but a
		// failed lookup means we can't honor the operator's configured
		// recipients, and silently sending primary-only would be a
		// silent drop. Fail loud; the operator retries.
		return nil, fmt.Errorf("resolve customer additional emails: %w", err)
	}
	// Stored entries equal to the To address are skipped (the operator
	// may have typed one of the CC addresses as the To override).
	kept := cust.AdditionalEmails[:0:0]
	for _, a := range cust.AdditionalEmails {
		if !strings.EqualFold(a, strings.TrimSpace(to)) {
			kept = append(kept, a)
		}
	}
	return kept, nil
}

// listStripeRefunds returns the refunds made in Stripe outside Hardcount on
// the invoice's payments (ADR-134), oldest first: recorded as a credit note,
// flagged, or neither. An invoice without any returns an empty list.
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
	respond.List(w, r, respond.Window(refunds, page), len(refunds))
}

// DismissStripeRefundRequest is the body of
// POST /v1/invoices/{id}/stripe-refunds/{stripe_refund_id}/dismiss.
type DismissStripeRefundRequest struct {
	Note string `json:"note"`
}

// dismissStripeRefund records that the operator handled a flagged refund
// made in Stripe outside Hardcount, with their note (ADR-134). The audit row
// is written in the dismissal's transaction.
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
	respond.JSON(w, r, http.StatusOK, row)
}

// listDisputes returns the card disputes Stripe reported against the
// invoice's payments (#979), oldest first. An invoice without any returns an
// empty list.
func (h *Handler) listDisputes(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// One invoice's disputes are read whole and paged here.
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
	respond.List(w, r, respond.Window(disputes, page), len(disputes))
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

	// One shared context builder across emailed/downloaded/hosted PDFs.
	bt, ci, cnInfos, err := BuildPDFContext(r.Context(), h.customers, h.settings, h.pdfCreditNotes, tenantID, inv)
	if err != nil {
		slog.ErrorContext(r.Context(), "invoice pdf context", "invoice_id", inv.ID, "error", err)
		respond.InternalError(w, r)
		return
	}
	pdfBytes, err := RenderPDF(r.Context(), inv, items, bt, cnInfos, ci)
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=\""+inv.InvoiceNumber+".pdf\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

// DocumentRefusal is why the invoice has no PDF, or nil. A top-up its payment
// never issued, an unpaid one or one withdrawn, has no number and is not a
// bill: its document is the invoice its payment issues. Both PDF routes, the
// operator's and the hosted page's, answer with it.
func DocumentRefusal(inv domain.Invoice) error {
	if inv.BillingReason == domain.BillingReasonTopup && (inv.Status == domain.InvoiceDraft || inv.Status == domain.InvoiceVoided) {
		return errs.InvalidState("A top-up has no document until it is paid.")
	}
	return nil
}
