package invoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/api/timefilter"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/timeline"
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
//     and a failed refund's provider reason;
//   - a payment-recovery run's rows (resource "dunning_run") give the
//     actor of an operator's resolve.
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

// NoPaymentMethodNotifier emails the customer a payment-update link when a
// finalized invoice can't be auto-charged because no payment method is on
// file. Structurally identical to the billing engine's notifier of the same
// name (wired to the same adapter in wire.go) — declared locally so the
// invoice package doesn't import the billing engine (zero cross-domain
// imports). Optional; nil means no-PM finalize just queues for retry.
type NoPaymentMethodNotifier interface {
	NotifyNoPaymentMethod(ctx context.Context, tenantID string, inv domain.Invoice, trigger string) (domain.NotifyOutcome, error)
}

// Collector collects one finalized invoice now: credits, then the saved card,
// or the setup-link email when there is none. Satisfied by the billing
// engine's CollectInvoice, which is the same collector the auto-charge sweep
// runs. Declared here so the invoice package doesn't import billing. at nil
// means the instant bound on ctx.
type Collector interface {
	CollectInvoice(ctx context.Context, tenantID, invoiceID string, at *time.Time)
}

// PaymentCanceler stops an invoice from being payable at Stripe. Satisfied by
// *payment.Stripe.
//
// StopCollection is a void's: expire any live Checkout session, then cancel
// the PaymentIntent if Stripe allows it (it refuses for Checkout-owned PIs —
// the session expiry is what stops those). Every void runs it from
// Service.AfterVoid.
//
// ExpireCheckoutSessions is a write-off's: the same session expiry, without
// the PaymentIntent cancel. Service.MarkUncollectible runs it.
type PaymentCanceler interface {
	StopCollection(ctx context.Context, tenantID string, inv domain.Invoice)
	ExpireCheckoutSessions(ctx context.Context, tenantID string, inv domain.Invoice)
}

// DunningResolver resolves active dunning runs when an invoice is voided or
// paid: Service.AfterVoid on every void, and this handler on a write-off or
// an offline payment.
type DunningResolver interface {
	ResolveByInvoice(ctx context.Context, tenantID, invoiceID string, resolution domain.DunningResolution) error
}

// DunningTimelineFetcher fetches dunning data for payment timeline.
type DunningTimelineFetcher interface {
	ListRunsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDunningRun, error)
	ListEvents(ctx context.Context, tenantID, runID string) ([]domain.InvoiceDunningEvent, error)
}

// EmailSender sends invoice-related emails. ctx must carry livemode
// (set by auth middleware) so the underlying enqueue / brand lookup
// stamps the right tenant_settings + email_outbox row.
type EmailSender interface {
	SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff bool) error
	// SendTopupOffer sends an unpaid top-up's link: "Buy prepaid credit".
	// payCents is what the customer pays, credit what they get.
	SendTopupOffer(ctx context.Context, tenantID, invoiceID, to string, cc []string, customerName string, payCents int64, credit domain.TopupCredit, currency, publicToken string) error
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
	// DeliveryState is the provider-confirmed outcome layered over
	// Status (ADR-098): unknown / delivered / bounced / complained.
	DeliveryState string
	To            string // resolved from payload
	// AttemptNumber pairs a dunning_warning email with the retry
	// attempt it warns about (payload attempt_number = run.AttemptCount
	// at send time). 0 for non-dunning types and legacy rows.
	AttemptNumber int
	// Trigger names why the row was enqueued (payload trigger), for
	// types where two visually-identical rows can share one invoice —
	// today the setup-link email: finalize_no_pm /
	// auto_charge_retry_no_pm / operator_resend. Empty for legacy rows
	// and types that carry no trigger.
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

// RefundIssuer issues a direct refund on a paid invoice. Concretely this
// creates + issues a refund credit note atomically; the handler doesn't need
// to know about credit notes as a data model. Backed by creditnote.Service.
type RefundIssuer interface {
	IssueRefund(ctx context.Context, tenantID string, input RefundInput) (domain.CreditNote, error)
}

// RefundInput is the handler-facing refund request. AmountCents=0 means
// "refund the full remaining refundable amount".
type RefundInput struct {
	InvoiceID   string
	AmountCents int64
	Reason      string
	Description string
}

// validRefundReasons matches Stripe's refund reason enum plus "other" as the
// catch-all. Constrained at the edge so the UI can render a dropdown and the
// audit log has a stable vocabulary.
var validRefundReasons = map[string]bool{
	"duplicate":             true,
	"fraudulent":            true,
	"requested_by_customer": true,
	"other":                 true,
}

type Handler struct {
	svc             *Service
	customers       CustomerGetter
	settings        TenantSettingsReader
	creditNotes     CreditNoteLister
	pdfCreditNotes  IssuedCreditNoteLister
	charger         PaymentCharger
	paymentSetups   PaymentSetupGetter
	dunning         DunningResolver
	emailEvents     EmailEventLister
	topupGrants     TopupGrantReader
	dunningTimeline DunningTimelineFetcher
	emailSender     EmailSender
	refundIssuer    RefundIssuer
	auditLogger     auditWriter
	noPMNotifier    NoPaymentMethodNotifier
	auditStamps     AuditStampFetcher
	subscriptions   SubscriptionLabeler
	collector       Collector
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
	Dunning           DunningResolver
	DunningTimeline   DunningTimelineFetcher
	RefundIssuer      RefundIssuer
}

func NewHandler(svc *Service, customers CustomerGetter, settings TenantSettingsReader, deps HandlerDeps) *Handler {
	return &Handler{
		svc:             svc,
		customers:       customers,
		settings:        settings,
		creditNotes:     deps.CreditNotes,
		pdfCreditNotes:  deps.IssuedCreditNotes,
		charger:         deps.Charger,
		paymentSetups:   deps.PaymentSetups,
		dunning:         deps.Dunning,
		dunningTimeline: deps.DunningTimeline,
		refundIssuer:    deps.RefundIssuer,
	}
}

// SetEmailSender configures email sending for invoice notifications.
func (h *Handler) SetEmailSender(sender EmailSender) {
	h.emailSender = sender
}

// SetEmailConfigured records whether this server can send email
// (email.Sender.IsConfigured at boot). Without it, send and resend-setup-link
// answer 409 email_not_configured.
func (h *Handler) SetEmailConfigured(configured bool) { h.emailConfigured = configured }

// SetAuditStamps wires the timeline's audit enrichment (ADR-104, ADR-128).
func (h *Handler) SetAuditStamps(f AuditStampFetcher) { h.auditStamps = f }

// SetSubscriptionLabeler wires the subscription name the timeline links to
// (ADR-128). Optional: when nil, rows carry no subscription link.
func (h *Handler) SetSubscriptionLabeler(l SubscriptionLabeler) { h.subscriptions = l }

// SetNoPaymentMethodNotifier wires the dispatcher behind the operator's
// "resend payment setup link" action. Optional; nil disables the resend.
func (h *Handler) SetNoPaymentMethodNotifier(n NoPaymentMethodNotifier) {
	h.noPMNotifier = n
}

// SetCollector wires the collector that finalize calls right after the
// commit. Optional; nil leaves a finalized invoice to the auto-charge sweep.
func (h *Handler) SetCollector(c Collector) { h.collector = c }

// SetEmailEvents wires the email_outbox lister used by the timeline
// to surface customer-notification events. Optional — when nil, the
// timeline omits the email rows but the rest of it (lifecycle,
// charge attempts, credit notes, dunning) renders unchanged.
func (h *Handler) SetEmailEvents(lister EmailEventLister) {
	h.emailEvents = lister
}

// SetTopupGrants wires the read of a paid top-up's grant, for its "Credit
// added" row. When nil, the timeline has no such row.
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
	r.Post("/{id}/line-items", h.addLineItem)
	r.Post("/{id}/send", h.sendEmail)
	r.Post("/{id}/resend-setup-link", h.resendSetupLink)
	r.Post("/{id}/collect", h.collectPayment)
	r.Post("/{id}/refund", h.refund)
	r.Post("/{id}/retry-tax", h.retryTax)
	r.Post("/{id}/rotate-public-token", h.rotatePublicToken)
	// Stripe-parity offline-payment recovery. Lets the operator mark
	// an unpaid (or uncollectible) invoice as paid without going
	// through a PaymentIntent — for cheque, wire, cash, or any
	// out-of-band collection. Stripe's equivalent is the
	// paid_out_of_band=true flag on POST /v1/invoices/{id}/pay.
	r.Post("/{id}/record-payment", h.recordOfflinePayment)
	// Stripe-parity uncollectible mark — operator-driven path. The
	// dunning automation reaches this same service method via the
	// mark_uncollectible final-action; this endpoint lets the
	// operator do it directly without waiting for retries.
	r.Post("/{id}/mark-uncollectible", h.markUncollectible)
	r.Get("/{id}/payment-timeline", h.paymentTimeline)
	r.Get("/{id}/unused-credit", h.unusedCredit)
	r.Get("/{id}/disputes", h.listDisputes)
	r.Post("/{id}/disputes/{dispute_id}/record-loss", h.recordDisputeLoss)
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

func (h *Handler) addLineItem(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input AddLineItemInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	item, err := h.svc.AddLineItem(r.Context(), tenantID, id, input)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	respond.JSON(w, r, http.StatusCreated, item)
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
	paymentStatus, ok := respond.ParseFilter(w, r, "payment_status", domain.PaymentPending, domain.PaymentProcessing,
		domain.PaymentSucceeded, domain.PaymentFailed, domain.PaymentUnknown)
	if !ok {
		return
	}

	attention, ok := respond.ParseFilter(w, r, "attention", AttentionDisputeOpen, AttentionOutsideReturnUnrecorded)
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
	if h.topupGrants != nil && inv.IsPaidTopup() {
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

// unusedCredit answers what refunding a paid top-up's unused credit would do:
// all of it, or credit_cents of it.
func (h *Handler) unusedCredit(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	ask := domain.TopupRefundAsk{RetireAll: true}
	if v := r.URL.Query().Get("credit_cents"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			respond.ValidationField(w, r, "credit_cents", "credit_cents is not a positive whole number of cents.")
			return
		}
		ask = domain.TopupRefundAsk{RetireCents: n}
	}
	preview, err := h.svc.PreviewTopupRefund(r.Context(), tenantID, chi.URLParam(r, "id"), ask)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	respond.JSON(w, r, http.StatusOK, preview)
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
	// wrote the finalize audit row (finalizeHook). The tax retry finalizes a
	// draft through the same hook, inside its tax write's transaction.

	// No automatic "here's your invoice" email on finalize while Stripe is
	// connected. Hardcount auto-charges the saved card (Stripe
	// charge_automatically model), so the customer's touchpoint is the
	// payment receipt on success (fired from the Stripe webhook) or the "set
	// up payment method" email below when there's no card on file — matching
	// cycle invoices and Stripe's auto-charge behavior, where finalizing an
	// auto-charged invoice does NOT email the invoice. Without Stripe for the
	// invoice's mode the collector below emails the invoice itself instead,
	// once (ADR-060 amendment 2026-10-30), as for a send-invoice tenant.
	// Operators can still send it explicitly via POST /{id}/send.

	// Collect now through the billing engine's one collector (credits, then
	// the card, or the setup-link email). The finalize write already queued
	// the invoice, so if this is unwired or the process dies mid-call the
	// auto-charge sweep collects it on its next tick. It runs on the
	// request's instant, so the setup-link email it may enqueue carries the
	// invoice's billing anchor (ADR-104).
	if h.collector != nil {
		h.collector.CollectInvoice(r.Context(), tenantID, inv.ID, nil)
		// Respond with the post-collection state (paid, failed, or still
		// queued), as the caller saw it before collection moved here.
		if collected, err := h.svc.Get(r.Context(), tenantID, inv.ID); err == nil {
			inv = collected
		} else {
			slog.WarnContext(r.Context(), "reload after collect failed; responding with the finalized invoice",
				"invoice_id", inv.ID, "error", err)
		}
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
	// legs (stop collection at Stripe, tax reversal, close the dunning run),
	// the same for every void path.
	inv, err := h.svc.Void(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	respond.JSON(w, r, http.StatusOK, inv)
}

// noPMTriggerOperatorResend is the setup email's trigger when an operator
// resends it, as billing's noPMTrigger values name the others.
const noPMTriggerOperatorResend = "operator_resend"

// resendSetupLink re-emails the customer the payment-METHOD setup link for a
// finalized, unpaid invoice with no card on file — the "Resend setup link"
// nudge on the no_payment_method attention card. It re-sends the SAME email the
// engine auto-sent at finalize (NotifyNoPaymentMethod → Stripe Checkout in
// SETUP mode → engine auto-charges once a card is attached), which matches that
// state's auto-charge-on-attach model. This is deliberately distinct from
// POST /{id}/send, which emails the hosted-invoice "pay this invoice" link
// (Checkout in PAYMENT mode) — a different collection path for states where the
// operator wants the customer to pay directly.
func (h *Handler) resendSetupLink(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	// Finalized-unpaid, or WRITTEN OFF and unpaid. Draft/voided/paid invoices
	// have no setup link to resend.
	//
	// `uncollectible` is admitted because attaching a card is account-scoped
	// payment-method capture, not payment of this invoice — the same
	// distinction ADR-110 drew when it removed the customer's Pay button but
	// deliberately KEPT the "add a payment method" button beside it. Without
	// it, bad-debt recovery had no on-ramp: the operator's charge answers 422
	// "customer has no payment method set up", terminal invoices expose no
	// `attention` so the banner offering this action never renders, and this
	// endpoint 409'd on status — a closed loop around the exact scenario
	// recovery exists for, a customer returning with a NEW card (walked
	// 2026-08-05, FLOW D6).
	//
	// The copy MUST differ: see notifyRecoveryScoped below.
	collectible := (inv.Status == domain.InvoiceFinalized || inv.Status == domain.InvoiceUncollectible) &&
		inv.PaymentStatus != domain.PaymentSucceeded
	if !collectible {
		respond.ConflictCoded(w, r, "", "invoice_not_collectible",
			"setup link can only be resent for an unpaid invoice that is finalized or written off")
		return
	}
	// The setup-link email tells the CUSTOMER "add a payment method and we'll
	// collect it automatically". No charge path collects an invoice whose
	// payment is in flight, so sending it would be a promise the engine cannot
	// keep yet.
	if b := domain.PaymentBlocksAction(inv, domain.ActionResendSetupLink); b.Blocked {
		respond.ConflictCoded(w, r, "", b.Code, b.Message)
		return
	}
	if h.noPMNotifier == nil {
		slog.ErrorContext(r.Context(), "resend setup link: no-PM notifier not wired", "invoice_id", inv.ID)
		respond.InternalError(w, r)
		return
	}
	// Refuse before the notifier mints a single-use payment-update token
	// for an email that cannot be delivered.
	if !h.emailConfigured {
		respond.FromError(w, r, errs.EmailNotConfigured(), "invoice")
		return
	}
	// The TRUE cause: an operator clicked Resend. The row used to say
	// "finalize_no_pm" — a finalize that never ran.
	outcome, err := h.noPMNotifier.NotifyNoPaymentMethod(r.Context(), tenantID, inv, noPMTriggerOperatorResend)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if outcome == domain.NotifySkippedNoEmail {
		// Pre-fix this fell through to 200 {"status":"sent"} — a success
		// toast for a send that never happened (the notifier's no-email
		// skip was a silent nil). The typed outcome makes the endpoint
		// honest: nothing was sent, tell the operator what works instead.
		msg := "customer has no email on file — add one on the customer record, or copy the setup link from the customer page and share it directly"
		if h.svc.setupLinkCopyOff {
			// The customer page can't make a link to copy without
			// CUSTOMER_PORTAL_URL, so don't offer it.
			msg = "customer has no email on file — add one on the customer record, then resend"
		}
		respond.ConflictCoded(w, r, "", "no_email_on_file", msg)
		return
	}

	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionSend, "invoice", inv.ID, inv.InvoiceNumber, map[string]any{
			"action":         "resend_setup_link",
			"invoice_number": inv.InvoiceNumber,
			"customer_id":    inv.CustomerID,
		})
	}

	respond.JSON(w, r, http.StatusOK, map[string]string{"status": "sent"})
}

// markUncollectible is the operator's bad-debt write-off. The write and its
// event happen in invoice.Service.MarkUncollectible, the writer dunning's
// final action uses too. This handler also closes the invoice's dunning run,
// open or escalated, as invoice_not_collectible, so retries stop at once
// (Stripe and Recurly stop dunning on a write-off too).
func (h *Handler) markUncollectible(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.MarkUncollectible(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	// The marked_uncollectible audit row is written by service.MarkUncollectible
	// (the canonical writer, with richer metadata). The handler-level write that
	// used to live here — added under the mistaken belief no row existed — made
	// every operator mark-uncollectible produce TWO identical audit rows.

	// Close the invoice's dunning run. Best-effort: the write-off has
	// committed, so a failure is logged. An active run then closes at its next
	// retry; an escalated one stays escalated, which beside a written-off
	// invoice is how a write-off policy ends too and needs nothing.
	if h.dunning != nil {
		if err := h.dunning.ResolveByInvoice(r.Context(), tenantID, id, domain.ResolutionInvoiceNotCollectible); err != nil {
			slog.WarnContext(r.Context(), "the invoice is written off but closing its dunning run failed; an active run closes at its next retry; an escalated one stays escalated, which beside a written-off invoice needs nothing",
				"invoice_id", id, "error", err)
		}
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
// The service closes the invoice's dunning run and expires its open
// Checkout page after the commit.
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
// archive leak). Only finalized/paid/voided invoices carry tokens — draft
// invoices return 422, matching the store-level guard in SetPublicToken.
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
	token, err := GeneratePublicToken()
	if err != nil {
		slog.ErrorContext(r.Context(), "rotate public token: generate", "invoice_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}
	if err := h.svc.SetPublicToken(r.Context(), tenantID, id, token); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	inv.PublicToken = token

	if h.auditLogger != nil {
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
	}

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
	if customers == nil {
		// JSON-only handler wiring (tests) — no stored list to default
		// from. Production always wires the customer getter.
		return nil, nil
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

func (h *Handler) collectPayment(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}

	// finalized only. A written-off invoice is deliberately NOT chargeable
	// here (ADR-113): charge-the-written-off-object is a Stripe-only pattern,
	// and its three refusal gates existed only because the charged object
	// carried stale state. Recovery of a returned customer runs on NORMAL
	// rails — a fresh recovery invoice — and a written-off invoice is settled
	// by RECORDING writers only (offline payment, the stale-hold sweep's settle).
	// An unpaid top-up is charged too: its payment issues it. A team's own
	// code may call this route for a top-up; its Idempotency-Key replays the
	// first answer, so a retry never charges twice.
	if err := collectRefusal(inv); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if inv.AmountDueCents <= 0 {
		// Unpaid with nothing due: an earlier credit apply covered the
		// invoice and the settle after it failed, a lost deadlock included
		// (ADR-136). Settle it now, so Collect sent again finishes. No card
		// is needed, so this comes before the charge claim.
		h.collectNothingDue(w, r, tenantID, id)
		return
	}

	// Per-invoice charge lease (2026-07-21 snapshot-race audit): manual
	// collect was the one charge initiator outside the mutual-exclusion
	// ring — a concurrent sweep/dunning charge, or a credit apply landing
	// between the read above and the charge below, meant a double charge
	// or an overcharge at the stale pre-credit amount. The claim's CAS
	// re-asserts the chargeable predicate against committed truth.
	hold, err := h.svc.ClaimChargeForManualCollect(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if !hold.Held() {
		h.refusedClaim(w, r, tenantID, id)
		return
	}

	// Post-credit truth (ADR-088): drain the balance, then charge the RELOADED
	// remainder — never the handler snapshot. Charging pre-credit would
	// consummate exactly the overcharge the sweep exists to avoid.
	//
	// This runs BEFORE the payment-method check, which is the order the engine
	// sweep has always used (billing/engine.go applies credit, then settles a
	// fully-covered invoice with MarkPaid and no payment method involved). This
	// handler's comment claimed to "mirror the sweep" while doing the opposite:
	// it demanded a card first, so an invoice a customer's balance covered
	// ENTIRELY was refused for want of a card it never needed — and the
	// zero-due branch below, whose whole premise is "settle without a card
	// charge", was unreachable without one.
	//
	// Bad-debt recovery is where that bites hardest: goodwill credit issued
	// during dunning is exactly how a written-off invoice gets covered, and the
	// customer who was written off is the least likely to have a working card
	// on file.
	inv, err = h.svc.ApplyCreditBalance(r.Context(), tenantID, id)
	if err != nil {
		// Release the hold and answer 503: no charge was sent. Collect sent
		// again applies no credit twice, because ApplyCreditBalance re-reads
		// the amount due under the invoice's row lock.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "credit")
		return
	}
	if inv.AmountDueCents <= 0 {
		// Credits covered it — settle without a card charge, and without ever
		// asking whether there was a card. No charge was sent, so the hold is
		// released either way; left set, it would wait for the stale-hold
		// sweep (ADR-127).
		settled, serr := h.svc.SettleZeroDue(r.Context(), tenantID, id)
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		if serr != nil {
			// A settle that lost a deadlock or a lock wait may be sent again:
			// no charge was sent, and the credit applied above stays applied.
			// The resend finds nothing due, so it applies no credit and
			// settles the invoice from the credit already applied
			// (collectNothingDue, ADR-136). Only this branch: a deadlock or
			// lock wait after a card charge keeps its stored 500.
			respond.FromError(w, r, collectUnavailable(respond.ConcurrentChangeAsConflict(r, serr)), "invoice")
			return
		}
		// A credit-paid invoice is recovered exactly as a card-paid one is, so
		// its dunning run closes the same way. Without this the run stayed
		// active at $0: a no-card run's next retry is days away and
		// the dunning tick only touches due runs. SettleZeroDue can return the
		// invoice unsettled (not finalized, or no longer pending); a run on an
		// unpaid invoice stays open.
		if settled.Status == domain.InvoicePaid {
			h.resolveDunningRecovered(r.Context(), tenantID, id)
			h.auditNoChargeCollect(r.Context(), tenantID, settled, "credit")
		}
		respond.JSON(w, r, http.StatusOK, settled)
		return
	}

	ps, err := h.paymentSetups.GetPaymentSetup(r.Context(), tenantID, inv.CustomerID)
	if err != nil {
		// A failed read answers 503. Only a read that finds no card may
		// answer no_payment_method.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "customer")
		return
	}
	if ps.SetupStatus != domain.PaymentSetupReady || ps.StripeCustomerID == "" {
		// Provably pre-Stripe — free the lease so sweep/dunning aren't
		// locked out for the window. Any credit already applied STAYS applied:
		// it was legitimately owed to this invoice, and amount_due is now
		// correct for whatever settles it later.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.ConflictCoded(w, r, "", "no_payment_method", "customer has no payment method set up")
		return
	}

	// A card the bank refused for good on this invoice (lost, stolen and the
	// rest of domain.IsHardDecline, #966) is not charged again: the charge
	// cannot succeed, and the card networks charge merchants for retrying it.
	// Dunning retries already skip it; Collect used to charge it anyway.
	// Provably pre-Stripe, so the hold is released. A read error refuses too:
	// "no refusal" is not known.
	refusedCode, err := h.svc.CardRefusedForGood(r.Context(), tenantID, id, ps.StripePaymentMethodID)
	if err != nil {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if refusedCode != "" {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.ConflictCoded(w, r, "", "card_refused",
			"the customer's bank refused this card for good (Stripe's decline code is "+refusedCode+"), so Hardcount won't charge it again. Send the customer a setup link to add a different card, or they can pay on the hosted invoice page")
		return
	}

	// On the request's instant, as finalize's collect.
	charged, err := h.charger.ChargeInvoiceNow(r.Context(), tenantID, inv, hold, ps.StripeCustomerID, ps.StripePaymentMethodID)
	if err != nil {
		// ADR-026 boundary sanitization: ChargeInvoice wraps a
		// *payment.PaymentError which respond.FromError detects and
		// surfaces via OperatorSafeMessage() — humanized decline
		// reason or "Payment provider rejected the request" instead
		// of raw Stripe SDK strings (idempotency conflicts, etc.).
		//
		// Answer 503 when the charge stopped before its first request to
		// Stripe: no card can have been charged, so Collect may be sent
		// again. Any other error keeps its own answer, because a request may
		// have reached Stripe.
		if errors.Is(err, domain.ErrChargeNotSent) {
			err = collectUnavailable(err)
		}
		respond.FromError(w, r, err, "payment")
		return
	}

	// A paid invoice ends its dunning run as recovered. Only a paid one: the
	// charge also returns without an error when Stripe is still processing
	// the payment, or when another writer settled the invoice first. A
	// processing payment keeps its run. Its settle resolves the run if it
	// succeeds, and the run continues on its schedule if it fails; resolving
	// it here would leave a payment that later fails with no dunning run.
	// For a paid invoice this is a second try: the settle has already
	// resolved the run, best effort.
	if charged.Status == domain.InvoicePaid {
		h.resolveDunningRecovered(r.Context(), tenantID, id)
	}

	// Explicit audit row for the money-movement action — "Collected payment on
	// INV-NNN", the row an auditor looks for when money left the customer's card
	// outside a billing run. Written for a payment still processing too: it is
	// the audit log's only row for this charge (a later settle writes no
	// operator row). payment_status says which outcome the click had. A
	// declined Collect returns above and writes no row here; its charge
	// attempt records the actor.
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCollect, "invoice", charged.ID, charged.InvoiceNumber, map[string]any{
			"invoice_number": charged.InvoiceNumber,
			"amount_cents":   inv.AmountDueCents,
			"currency":       inv.Currency,
			"payment_status": string(charged.PaymentStatus),
		})
	}

	respond.JSON(w, r, http.StatusOK, charged)
}

// collectRefusal returns the 409 that says why Collect refuses inv. It is nil
// when inv is open, unpaid, and has no charge whose outcome is unknown.
func collectRefusal(inv domain.Invoice) error {
	switch {
	case inv.Status == domain.InvoicePaid || inv.PaymentStatus == domain.PaymentSucceeded:
		return errs.InvalidState("invoice is already paid").WithCode("invoice_already_paid")
	case !inv.OpenForPayment():
		return errs.InvalidState("can only collect payment on a finalized invoice — for a written-off debt, issue a recovery invoice or record an offline payment").WithCode("not_payable")
	case inv.PaymentStatus == domain.PaymentUnknown:
		// Refuse, because the charge may have succeeded and a second one
		// could charge twice. PaymentBlocksAction gives the code and the
		// message that void, send and resend answer too.
		b := domain.PaymentBlocksAction(inv, domain.ActionCollectPayment)
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	return nil
}

// errNoAmountDue is the 409 for an invoice with nothing due that Collect did
// not mark paid. One of two things happened:
//
//   - credit covered the invoice after Collect read it. Collect sent again
//     marks it paid;
//   - SettleZeroDueWithoutClaim refused to mark it paid, because its tax is
//     pending or a payment is processing.
var errNoAmountDue = errs.InvalidState("invoice has no amount due").WithCode("no_amount_due")

// refusedClaim answers Collect after ClaimChargeForManualCollect gave it no
// hold. It reads the hold and the invoice again to say why:
//
//   - a charge hold is set, live or expired: 409 payment_in_flight (ADR-127);
//   - collectRefusal refuses the invoice as it now reads: that 409;
//   - nothing is due now: 409 no_amount_due;
//   - none of these, so a payment is under way, on the payment page for
//     example: 409 payment_in_progress.
//
// A failed read answers 503 collect_unavailable: the reason is not known, and
// nothing was done.
func (h *Handler) refusedClaim(w http.ResponseWriter, r *http.Request, tenantID, id string) {
	held, err := h.chargeHeld(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if held {
		respond.ConflictCoded(w, r, "", "payment_in_flight", domain.ChargeHoldRefusalMessage)
		return
	}
	current, err := h.svc.Get(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if err := collectRefusal(current); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if current.AmountDueCents <= 0 {
		respond.FromError(w, r, errNoAmountDue, "invoice")
		return
	}
	respond.ConflictCoded(w, r, "", "payment_in_progress", "a payment for this invoice is already in progress (a charge, or the customer paying on the payment page) or it is no longer chargeable — refresh and retry later")
}

// chargeHeld reports whether a charge hold is set on the invoice, live or
// expired. Collect calls it only after its claim or its settle refused, to
// choose the code it answers.
func (h *Handler) chargeHeld(ctx context.Context, tenantID, id string) (bool, error) {
	state, err := h.svc.ChargeHoldState(ctx, tenantID, id)
	if err != nil {
		return false, collectUnavailable(err)
	}
	return state != domain.ChargeHoldNone, nil
}

// collectUnavailable makes err a 503 collect_unavailable, so the client sends
// the same Collect again with the same Idempotency-Key. Call it only where no
// card can have been charged.
//
// It returns a not-found and a wrong state unchanged: respond.FromError
// answers them 404 and 409.
func collectUnavailable(err error) error {
	if errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrInvalidState) {
		return err
	}
	return errs.Unavailable("collect_unavailable", "the payment could not be started, and no card was charged — retry the request", err)
}

// collectNothingDue is Collect on a finalized, unpaid invoice with nothing
// due. A credit-covered settle that failed after its credit was applied
// leaves one. No charge is sent, so it takes no charge claim: the settle
// re-reads the invoice under its row lock and refuses while a charge hold is
// set. The dunning resolve and the audit row fire only when this call
// settled the invoice; a writer that settled it first owns them.
func (h *Handler) collectNothingDue(w http.ResponseWriter, r *http.Request, tenantID, id string) {
	settled, paid, err := h.svc.SettleZeroDueWithoutClaim(r.Context(), tenantID, id)
	if err != nil {
		// Nothing commits before this settle, so one that lost a deadlock or
		// a lock wait may be sent again (ADR-136).
		respond.FromError(w, r, collectUnavailable(respond.ConcurrentChangeAsConflict(r, err)), "invoice")
		return
	}
	if !paid {
		if err := collectRefusal(settled); err != nil {
			respond.FromError(w, r, err, "invoice")
			return
		}
		held, err := h.chargeHeld(r.Context(), tenantID, id)
		if err != nil {
			respond.FromError(w, r, err, "invoice")
			return
		}
		if held {
			respond.ConflictCoded(w, r, "", "payment_in_flight", domain.ChargeHoldRefusalMessage)
			return
		}
		respond.FromError(w, r, errNoAmountDue, "invoice")
		return
	}
	h.resolveDunningRecovered(r.Context(), tenantID, id)
	// "nothing_due": nothing was left to pay when Collect ran, so Collect
	// applied no credit itself. credits_applied_cents shows what covered it.
	h.auditNoChargeCollect(r.Context(), tenantID, settled, "nothing_due")
	respond.JSON(w, r, http.StatusOK, settled)
}

// auditNoChargeCollect writes the collect row for an invoice Collect settled
// with no card charge. It is the row the card path writes too: the one an
// auditor looks for to see how an invoice was paid outside a billing run.
func (h *Handler) auditNoChargeCollect(ctx context.Context, tenantID string, settled domain.Invoice, paidWith string) {
	if h.auditLogger == nil {
		return
	}
	_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionCollect, "invoice", settled.ID, settled.InvoiceNumber, map[string]any{
		"invoice_number":        settled.InvoiceNumber,
		"credits_applied_cents": settled.CreditsAppliedCents,
		"currency":              settled.Currency,
		"paid_with":             paidWith,
	})
}

// releaseCollectHold frees Collect's charge hold on a path that sent no
// charge. The store runs the release even if the operator's request has gone
// away; a failure is logged, and the hold then waits for the stale-hold
// sweep (ADR-127), which refuses the invoice an hour or more.
func (h *Handler) releaseCollectHold(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold) {
	if err := h.svc.ReleaseChargeClaim(ctx, tenantID, invoiceID, hold); err != nil {
		slog.WarnContext(ctx, "collect payment: releasing the charge hold failed — the invoice waits for the stale-hold sweep",
			"invoice_id", invoiceID, "error", err)
	}
}

// resolveDunningRecovered closes the invoice's active dunning run, if any, as
// payment_recovered after collect settled it, whether by card or from credit.
// Best-effort: the payment has already committed, so a failure is logged: an
// active run closes at its next retry; an escalated one stays open until
// resolved by hand (runbook: Force-resolve a stuck dunning run).
func (h *Handler) resolveDunningRecovered(ctx context.Context, tenantID, invoiceID string) {
	if h.dunning == nil {
		return
	}
	if err := h.dunning.ResolveByInvoice(ctx, tenantID, invoiceID, domain.ResolutionPaymentRecovered); err != nil {
		slog.WarnContext(ctx, "failed to resolve dunning after collect payment", "invoice_id", invoiceID, "error", err)
	}
}

// RefundRequest is the POST /v1/invoices/{id}/refund body. The handler turns
// it into a RefundInput for the RefundIssuer.
type RefundRequest struct {
	AmountCents int64  `json:"amount_cents"`
	Reason      string `json:"reason"`
	Description string `json:"description"`
}

// refund issues a direct refund on a paid invoice. Convenience wrapper around
// creditnote.Service.CreateRefund — the caller passes a reason + optional
// amount and gets back the issued credit note (which carries the Stripe
// refund ID and status). For partial refunds, amount_cents < amount_paid;
// default (amount_cents=0) refunds the full remaining refundable balance.
func (h *Handler) refund(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	if h.refundIssuer == nil {
		respond.Validation(w, r, "refund provider not configured")
		return
	}

	var body RefundRequest
	// Strict: amount_cents=0 means "refund everything still refundable", so a
	// dropped `amount` key would be a full card refund.
	if !respond.DecodeStrict(w, r, &body) {
		return
	}

	if body.AmountCents < 0 {
		respond.Validation(w, r, "amount_cents must be non-negative")
		return
	}
	if body.Reason == "" {
		respond.Validation(w, r, "reason is required")
		return
	}
	if !validRefundReasons[body.Reason] {
		respond.Validation(w, r, "reason must be one of: duplicate, fraudulent, requested_by_customer, other")
		return
	}

	cn, err := h.refundIssuer.IssueRefund(r.Context(), tenantID, RefundInput{
		InvoiceID:   id,
		AmountCents: body.AmountCents,
		Reason:      body.Reason,
		Description: body.Description,
	})
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	if h.auditLogger != nil {
		// Label the row with the invoice number so it reads "Refunded
		// INV-NNN" (a money-out action), matching finalize/void rows.
		refundLabel := ""
		if refInv, gErr := h.svc.Get(r.Context(), tenantID, id); gErr == nil {
			refundLabel = refInv.InvoiceNumber
		} else {
			// The refund ALREADY happened — money moved — so the row is written
			// either way, unlabelled; dropping it would be worse.
			slog.WarnContext(r.Context(), "refund audit row will be unlabelled: invoice re-read failed",
				"invoice_id", id, "credit_note_id", cn.ID, "error", gErr)
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRefund, "invoice", id, refundLabel, map[string]any{
			"invoice_id":          id,
			"credit_note_id":      cn.ID,
			"credit_note_number":  cn.CreditNoteNumber,
			"refund_amount_cents": cn.RefundAmountCents,
			"stripe_refund_id":    cn.StripeRefundID,
			"refund_status":       string(cn.RefundStatus),
			"reason":              cn.Reason,
			"currency":            cn.Currency,
		})
	}

	respond.JSON(w, r, http.StatusOK, cn)
}

// retryTax re-runs tax calculation against a draft invoice in
// tax_status pending. Backs the "Retry tax" action surfaced
// by the unified Attention shape. Idempotent — each call increments
// tax_retry_count and rewrites the per-line + invoice-level tax fields.
//
// 200 with the updated invoice (carrying the new Attention) on
// success or post-retry failure (a "still failing" retry is not an
// HTTP error — the dashboard wants the new code to render). 409 when
// the gate fails (status != draft, or tax_status not retryable), and when
// the invoice was finalized while its tax was being calculated. 404 when the
// invoice doesn't exist. When the tax resolves but the auto-finalize fails,
// the call fails and the tax is not saved: the finalize rides on the tax write's
// transaction, so the invoice stays a draft with its tax pending. A state
// conflict answers 409 with a message naming the finalize; a database error
// answers 500 internal_error, and the server log names the cause. The
// retry_tax audit row is written only on success. A failed click still
// counts the try when the tax was pending (tax_retry_count and
// tax_next_retry_at change), and that leaves no audit row.
func (h *Handler) retryTax(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	// Snapshot the pre-retry attention reason for the audit trail so
	// post-mortems can answer "did the retry change anything?".
	before, _ := h.svc.Get(r.Context(), tenantID, id)

	inv, err := h.svc.RetryTax(r.Context(), tenantID, id)
	// RetryTax returns an invoice only when its tax write committed, and
	// then with no error: the click changed the tax and total, so audit it.
	if err == nil && h.auditLogger != nil {
		var beforeReason, afterReason string
		if before.Attention != nil {
			beforeReason = string(before.Attention.Reason)
		}
		if inv.Attention != nil {
			afterReason = string(inv.Attention.Reason)
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRetryTax, "invoice", inv.ID, inv.InvoiceNumber, map[string]any{
			"invoice_number":   inv.InvoiceNumber,
			"customer_id":      inv.CustomerID,
			"tax_status":       inv.TaxStatus,
			"tax_retry_count":  inv.TaxRetryCount,
			"before_attention": beforeReason,
			"after_attention":  afterReason,
			"tax_error_code":   inv.TaxErrorCode,
		})
	}
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}

	respond.JSON(w, r, http.StatusOK, inv)
}

// Causal tie-ranks for same-instant timeline cascades (one action's
// writes share its instant, such as a card-less finalize and the dunning
// start it causes; the rank encodes their causal order so ties never
// render effect-before-cause). Gaps left for future event kinds.
const (
	rankInvoiceCreated   = 10
	rankInvoiceFinalized = 20
	// A charge attempt CAUSES the dunning campaign that follows it, so a
	// same-instant decline must sort above "Payment recovery started"
	// (ADR-103 — with one payment owner the two are separate rows, and
	// effect-before-cause would be visible).
	rankChargeAttempt     = 25
	rankDunningStarted    = 30 // dunning_started, retry_scheduled
	rankRetryAttempted    = 40
	rankEscalated         = 50
	rankLifecycleTerminal = 60 // paid / voided / uncollectible
	// A top-up's credit is added by its payment, in the same transaction.
	rankCreditAdded = 61
	rankCreditNote  = 70
	// A credit note that left nothing due marks the invoice paid in its own
	// transaction: the paid row follows the note that caused it.
	rankPaidByNote = 71
	// A refund made in Stripe follows the payment it refunds (ADR-134).
	rankStripeRefund = 72
	// A dispute opens after the payment it disputes, and closes after it
	// opened.
	rankDisputeOpened   = 74
	rankDisputeClosed   = 76
	rankDunningResolved = 80
	rankEmail           = 90 // last: an email follows the event it announces (ADR-104)
)

func dunningEventRank(eventType domain.DunningEventType) int {
	switch eventType {
	case domain.DunningEventRetryAttempted:
		return rankRetryAttempted
	case domain.DunningEventEscalated:
		return rankEscalated
	case domain.DunningEventResolved:
		return rankDunningResolved
	default: // dunning_started, retry_scheduled, future kinds
		return rankDunningStarted
	}
}

// lifecycleAuditRows joins an invoice's audit entries to the lifecycle
// event types they transition (ADR-104 Invariant A, corrected boundary №2;
// ADR-128 rule 4). EXACT keys only: the top-level action for
// create/finalize/void, the frozen-vocabulary metadata discriminator for
// the two update-flavored transitions (ADR-090 froze the action set, so
// mark-uncollectible and record-payment ride action=update). Earliest
// row wins — each transition happens once, and Query returns
// newest-first, so the walk runs backwards. A transition with no audit
// row is simply absent: its timeline row names no actor, honest for
// pre-audit history.
func lifecycleAuditRows(entries []domain.AuditEntry) map[string]domain.AuditEntry {
	out := map[string]domain.AuditEntry{}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		key := ""
		switch e.Action {
		case domain.AuditActionCreate:
			key = "invoice.created"
		case domain.AuditActionFinalize:
			key = "invoice.finalized"
		case domain.AuditActionVoid:
			key = "invoice.voided"
		case domain.AuditActionUpdate:
			switch e.Metadata["action"] {
			case "marked_uncollectible":
				key = "invoice.marked_uncollectible"
			case "payment_recorded":
				key = "invoice.paid"
			}
		}
		if _, seen := out[key]; key != "" && !seen {
			out[key] = e
		}
	}
	return out
}

// sortInvoiceTimeline orders the invoice's rows by the full-precision
// instant, then the causal rank, then insertion order (callers append
// sources oldest-first).
func sortInvoiceTimeline(events []TimelineEvent) {
	timeline.SortStable(events,
		func(e TimelineEvent) time.Time { return e.sortAt },
		func(a, b TimelineEvent) bool { return a.tieRank < b.tieRank })
}

// TimelineEvent is one event of GET /v1/invoices/{id}/payment-timeline.
type TimelineEvent struct {
	Timestamp string `json:"timestamp"`
	// sortAt/tieRank are ordering-only, never serialized. sortAt is the
	// FULL-PRECISION source instant (the serialized Timestamp truncates
	// to seconds — sorting it inverted same-second pairs, the 2026-07-19
	// subscription-timeline class). tieRank orders true same-instant
	// cascades causally: one action's writes share its instant (a final
	// retry's escalation and the write-off it causes), and source-major
	// insertion rendered "Marked uncollectible" above the escalation
	// that caused it. See sortInvoiceTimeline.
	// ID is a stable per-row key for the SPA. Source rows use their own
	// row id (outbox id, attempt id, dunning event id, credit-note id);
	// synthesized lifecycle rows derive a deterministic one from the
	// invoice id + kind. Composite timestamp keys collided the moment
	// rows shared an instant (ADR-104).
	ID              string `json:"id"`
	Source          string `json:"source"` // "stripe" / "dunning" / "lifecycle" / "email" / "credit_note" / "dispute" / "stripe_refund"
	EventType       string `json:"event_type"`
	Status          string `json:"status"`
	Description     string `json:"description"`
	Error           string `json:"error,omitempty"`
	AmountCents     *int64 `json:"amount_cents,omitempty"`
	Currency        string `json:"currency,omitempty"`
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	AttemptCount    int    `json:"attempt_count,omitempty"`
	sortAt          time.Time
	tieRank         int
	// Detail is a sub-line rendered beneath the row's main
	// description. Used today on invoice.paid for the payment
	// instrument ("via Visa •••• 4242"); generic enough that
	// future event types can attach their own context (e.g.
	// "after 3 retry attempts" on the same row in the dunning-
	// recovered case). Empty = no sub-line. ADR-020.
	Detail string `json:"detail,omitempty"`
	// Line is the row as the activity line standard words it (ADR-128).
	// Description, Detail, Error, Status, AmountCents and Currency above
	// are filled from it (fillFromLine), so a client that reads only the
	// older fields shows the same words.
	Line activity.Line `json:"line"`
	// dunningEventID is the payment-recovery event a row tells; empty on
	// every other row. RecoveryRunLines keys the Dunning page's lines by it.
	dunningEventID string
}

// fillFromLine stamps the line's id and time and copies its words into the
// older fields: the title is the description, the meta line (detail parts
// and actor) is the detail, the problem is the error, the tone is the
// status, and the line's amount is the row's amount.
func (e *TimelineEvent) fillFromLine() {
	e.Line.ID = e.ID
	e.Line = activity.Stamp(e.Line, e.sortAt)
	e.Description = e.Line.Title
	e.Detail = activity.MetaText(e.Line)
	e.Error = e.Line.Problem
	e.Status = legacyStatus(e.Line.Tone)
	e.AmountCents, e.Currency = nil, ""
	if e.Line.Amount != nil {
		c := e.Line.Amount.Cents
		e.AmountCents, e.Currency = &c, e.Line.Amount.Currency
	}
}

func piFromEventMetadata(meta map[string]any) string {
	pi, _ := meta["payment_intent_id"].(string)
	return pi
}

// renderChargeAttempts renders the charge-attempt facts — the single
// source of payment rows on the timeline (ADR-103).
//
// Exactly three suppressions, all exact-keyed, no heuristics:
//
//   - a dunning row already carrying this attempt's PaymentIntent
//     absorbs it: the campaign row ("Payment retry 2 failed" with
//     its cause subline) is the richer telling of the same charge, and
//     it lifts the attempt's provider reason + amount onto itself;
//   - a SUCCEEDED attempt on a paid invoice defers to the "Invoice
//     paid" lifecycle row. That row is the superset — an invoice can
//     also become paid with no charge at all (credits, an offline
//     payment, a $0 total) — so it owns the success story;
//   - a dunning retry's below-minimum attempt defers to the retry's own
//     row ("Payment retry N refused by Stripe"). Stripe made no
//     PaymentIntent to key on, but a run ends at its one below-minimum
//     retry, so each run has at most one such row and one such attempt:
//     as many of these attempts are absorbed as there are rows, and one
//     renders for each row that is missing.
//
// `pending` attempts never render (in flight; the attention banner owns
// that), and a succeeded attempt on a NOT-paid invoice does render —
// that shape is an anomaly worth seeing.
func renderChargeAttempts(events []TimelineEvent, attempts []domain.InvoiceChargeAttempt, inv domain.Invoice) []TimelineEvent {
	dunningIdxByPI := recoveryRowsByPI(events)
	retryRefusedRows := 0
	for _, e := range events {
		if e.Line.Kind == kindRetryRefused {
			retryRefusedRows++
		}
	}
	sawSucceeded := false
	for _, a := range attempts {
		if a.Outcome == domain.ChargeAttemptSucceeded {
			sawSucceeded = true
		}
		switch a.Outcome {
		case domain.ChargeAttemptFailed, domain.ChargeAttemptUnknown:
		case domain.ChargeAttemptBelowMinimum:
			if a.Trigger == domain.ChargeTriggerDunningRetry && retryRefusedRows > 0 {
				retryRefusedRows--
				continue
			}
		case domain.ChargeAttemptSucceeded:
			if inv.PaidAt != nil {
				// The paid lifecycle row owns this success's story.
				continue
			}
		default: // pending
			continue
		}
		// The dunning row tells this charge better — hand it the
		// provider facts and drop the attempt row.
		if idx, ok := dunningIdxByPI[a.StripePaymentIntentID]; ok && a.StripePaymentIntentID != "" {
			liftAttempt(&events[idx], a, inv)
			continue
		}
		events = append(events, chargeAttemptRow(a, inv))
	}
	// Tripwire (ADR-103): a card-paid invoice with no succeeded attempt
	// means the one owner of payment rows is missing its fact — the
	// timeline will simply show no charge. Settlements with no charge
	// (offline payment, credit-covered, $0) have no PaymentIntent and
	// legitimately no attempt.
	if inv.PaidAt != nil && !sawSucceeded && inv.HasCardPayment() {
		slog.Warn("invoice is paid by card but has no succeeded charge attempt — payment row will be missing (ADR-103 single-source invariant)",
			"invoice_id", inv.ID, "payment_intent_id", inv.StripePaymentIntentID)
	}
	return events
}

// chargeAttemptRow renders one attempt at the instant its action decided
// (effective_at), in both modes.
func chargeAttemptRow(a domain.InvoiceChargeAttempt, inv domain.Invoice) TimelineEvent {
	return TimelineEvent{
		ID:              "attempt:" + a.ID,
		Timestamp:       a.EffectiveAt.Format(time.RFC3339),
		sortAt:          a.EffectiveAt,
		tieRank:         rankChargeAttempt,
		Source:          "payment",
		EventType:       "charge_attempt." + string(a.Outcome),
		PaymentIntentID: a.StripePaymentIntentID,
		Line:            attemptLine(a, inv),
	}
}

// formatPaymentCardDetail produces the sub-line shown under the
// "Invoice paid" row, e.g. "via Visa •••• 4242". Returns empty
// when card details aren't on the invoice — graceful: no
// sub-line. Brand titlecased per Stripe convention
// (visa→Visa, mastercard→Mastercard). ADR-020.
func formatPaymentCardDetail(brand, last4 string) string {
	if last4 == "" && brand == "" {
		return ""
	}
	display := brandDisplayName(brand)
	if display == "" {
		display = "card"
	}
	if last4 == "" {
		return "via " + display
	}
	return "via " + display + " •••• " + last4
}

// brandDisplayName converts Stripe's enum-form card brand to the
// title-cased form operators read on the dashboard. Mirrors
// Stripe's own display names so the timeline matches what
// operators see in the Stripe dashboard.
//
// Stripe's PaymentMethodCard.DisplayBrand returns one of: visa,
// mastercard, american_express, cartes_bancaires, diners_club,
// discover, eftpos_australia, interac, jcb, union_pay, other —
// "and may contain more values in the future" per the SDK
// comment. Unknown values fall through to a defensive
// title-case so a future-Stripe addition doesn't render as
// "cartes_bancaires" in the dashboard.
func brandDisplayName(brand string) string {
	switch strings.ToLower(brand) {
	case "visa":
		return "Visa"
	case "mastercard":
		return "Mastercard"
	case "amex", "american_express", "american express":
		return "American Express"
	case "discover":
		return "Discover"
	case "jcb":
		return "JCB"
	case "diners", "diners_club":
		return "Diners Club"
	case "unionpay", "union_pay":
		return "UnionPay"
	case "cartes_bancaires":
		return "Cartes Bancaires"
	case "eftpos_australia":
		return "Eftpos Australia"
	case "interac":
		return "Interac"
	case "other":
		return "Card"
	case "":
		return ""
	default:
		// Unknown brand — title-case each underscore-separated
		// segment so a future-Stripe value renders legibly without
		// requiring a Hardcount release.
		return titleCaseSnake(brand)
	}
}

// titleCaseSnake turns "cartes_bancaires" into "Cartes Bancaires"
// for unrecognised brands. Defensive default so new Stripe
// networks render passably.
func titleCaseSnake(s string) string {
	parts := strings.Split(s, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
	}
	return strings.Join(parts, " ")
}

// metaNumber reads a number an audit row's metadata carries (JSON decodes
// it as float64; a row built in Go may hold an int).
func metaNumber(m map[string]any, key string) (int64, bool) {
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	}
	return 0, false
}

// dunningRunEvents is one payment-recovery run and its events.
type dunningRunEvents struct {
	run    domain.InvoiceDunningRun
	events []domain.InvoiceDunningEvent
}

func (h *Handler) paymentTimeline(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID := auth.TenantID(ctx)
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(ctx, tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	// A draft has no activity yet, except an unpaid top-up: its link is sent
	// and its card charged before its payment issues it.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.JSON(w, r, http.StatusOK, map[string]any{"events": []TimelineEvent{}, "degraded": []string{}, "truncated": false})
		return
	}

	// Lane-degradation disclosure (2026-07-19 audit, finding 4): a
	// side-lane fetch failure used to be swallowed (`if err == nil`) — the
	// lane silently vanished, and a timeline missing its dunning rows is
	// indistinguishable from an invoice that never saw dunning. The core
	// lifecycle rows come from the invoice row itself (a failure there
	// 500s above); side lanes degrade LOUDLY instead: named in `degraded`,
	// logged, and bannered by the UI. `truncated` discloses the one capped
	// lane (credit notes, CreditNoteLaneCap).
	degraded := []string{}
	truncated := false
	degradedLane := map[string]bool{}
	degrade := func(lane string, err error) {
		slog.ErrorContext(ctx, "payment timeline: lane degraded", "lane", lane, "invoice_id", inv.ID, "error", err)
		if !degradedLane[lane] {
			degradedLane[lane] = true
			degraded = append(degraded, lane)
		}
	}
	// auditRows reads one resource's audit trail; a failure degrades the
	// audit lane (once) and the rows it would have enriched name no actor.
	auditRows := func(resourceType, resourceID string) []domain.AuditEntry {
		if h.auditStamps == nil {
			return nil
		}
		entries, err := h.auditStamps.ListByResource(ctx, tenantID, resourceType, resourceID)
		if err != nil {
			degrade("audit", err)
			return nil
		}
		return entries
	}

	// ── Read every source first, in lane order; build rows after. ──

	// The invoice's audit rows: its lifecycle rows' actors (ADR-128 rule
	// 4). Lifecycle rows derive from invoice state columns, so their actor
	// lives only in the audit log.
	lifecycle := lifecycleAuditRows(auditRows("invoice", inv.ID))

	// Credit notes. Issued notes only — drafts aren't activity yet, voided
	// notes vanish from the story the same way Stripe's do.
	var cns []domain.CreditNote
	if h.creditNotes != nil {
		if list, err := h.creditNotes.List(ctx, tenantID, inv.ID); err != nil {
			degrade("credit_notes", err)
		} else {
			// The lister fetches at most CreditNoteLaneCap notes; at the
			// cap we can't know what fell off, only that something may
			// have (the interface carries no total).
			if len(list) >= CreditNoteLaneCap {
				truncated = true
			}
			// Store returns created_at DESC — reverse so residual
			// exact-tie insertion order is causal (oldest first).
			slices.Reverse(list)
			cns = list
		}
	}

	// Customer emails. The payment-recovery emails (reminder, final notice)
	// are not rows of their own: each is a clause on the retry or
	// retries-ran-out row it belongs to, and its own entry lives on the
	// customer page's Sent emails card (Stripe shape —
	// docs.stripe.com/invoicing/send-email lists the email log on the
	// customer page). Reminders pair with their retry by the payload's
	// attempt_number = run.AttemptCount at send time (exact key, no index
	// heuristics); the payload carries no run id, so across multiple runs on
	// one invoice a repeated attempt number keeps the newest email —
	// accepted display nuance on an already-rare shape.
	var emails []EmailEventRow
	reminderByAttempt := map[int]EmailEventRow{}
	var escalationEmail *EmailEventRow
	if h.emailEvents != nil {
		if list, err := h.emailEvents.ListByInvoice(ctx, tenantID, inv.ID, inv.InvoiceNumber); err != nil {
			degrade("emails", err)
		} else {
			emails, reminderByAttempt, escalationEmail = recoveryEmails(list)
		}
	}

	// Payment-recovery runs and their events. ListRuns returns created_at
	// DESC — reverse so multi-run invoices append run 1 before run 2.
	var dunningRuns []dunningRunEvents
	if h.dunningTimeline != nil {
		if runs, err := h.dunningTimeline.ListRunsByInvoice(ctx, tenantID, id); err != nil {
			degrade("dunning", err)
		} else {
			slices.Reverse(runs)
			for _, run := range runs {
				evts, err := h.dunningTimeline.ListEvents(ctx, tenantID, run.ID)
				if err != nil {
					// One run's events failing still loses a slice of the
					// lane — disclose it, don't just skip the run.
					degrade("dunning", err)
					continue
				}
				dunningRuns = append(dunningRuns, dunningRunEvents{run: run, events: evts})
			}
		}
	}

	// Card disputes (#979).
	disputes, derr := h.svc.ListDisputes(ctx, tenantID, inv.ID)
	if derr != nil {
		degrade("disputes", derr)
	}

	// Refunds made in Stripe outside Hardcount (ADR-134).
	stripeRefunds, srerr := h.svc.ListStripeRefunds(ctx, tenantID, inv.ID)
	if srerr != nil {
		degrade("stripe_refunds", srerr)
	}

	// The credit a paid top-up granted, in its payment's transaction.
	var grant *topupGrant
	if h.topupGrants != nil && inv.IsPaidTopup() {
		if cents, expires, found, err := h.topupGrants.TopupGrant(ctx, tenantID, inv.ID); err != nil {
			degrade("credit", err)
		} else if found {
			grant = &topupGrant{cents: cents, expiresAt: expires}
		}
	}

	// Charge attempts: the one owner of payment rows (ADR-103).
	attempts, aerr := h.svc.ListChargeAttempts(ctx, tenantID, inv.ID)
	if aerr != nil {
		degrade("charge_attempts", aerr)
	}

	// What the payment-recovery events tell the lifecycle rows: how many
	// retries ran (the paid row says "After N retries"), and whether
	// exhaustion wrote the invoice off (the uncollectible row says "Payment
	// retries ran out").
	maxAttemptCount := 0
	writtenOffByRecovery := false
	for _, re := range dunningRuns {
		for _, evt := range re.events {
			if evt.AttemptCount > maxAttemptCount {
				maxAttemptCount = evt.AttemptCount
			}
			if evt.EventType == domain.DunningEventEscalated && escalationTokens(evt.Reason)[tokenInvoiceWrittenOff] {
				writtenOffByRecovery = true
			}
		}
	}

	sub := h.subscriptionLink(ctx, tenantID, inv)

	// ── Rows ──

	var events []TimelineEvent

	// Lifecycle rows synthesised from invoice columns. Without these,
	// freshly-finalized invoices that haven't seen a charge yet render an
	// empty timeline. Mirrors Stripe's "Invoice activity" section, which
	// always anchors on Created → Finalized.
	lifecycleActor := func(key string) *activity.Actor {
		if e, ok := lifecycle[key]; ok {
			return actorFrom(&e)
		}
		return nil
	}
	addLifecycle := func(idKind, eventType string, at time.Time, rank int, line activity.Line) int {
		events = append(events, TimelineEvent{
			ID:        "lifecycle:" + idKind + ":" + inv.ID,
			Timestamp: at.Format(time.RFC3339),
			sortAt:    at,
			tieRank:   rank,
			Source:    "lifecycle",
			EventType: eventType,
			Line:      line,
		})
		return len(events) - 1
	}
	addLifecycle("created", "invoice.created", inv.CreatedAt, rankInvoiceCreated,
		createdLine(inv, lifecycleActor("invoice.created"), sub))
	if inv.IssuedAt != nil {
		addLifecycle("finalized", "invoice.finalized", *inv.IssuedAt, rankInvoiceFinalized,
			finalizedLine(inv, lifecycleActor("invoice.finalized")))
	}
	// (Removed: synthetic "Payment deadline" event keyed off due_at.
	// Activity is for things that happened. The deadline is already
	// surfaced in the invoice header and the attention banner's `DueBy`
	// line.)
	if inv.VoidedAt != nil {
		addLifecycle("voided", "invoice.voided", *inv.VoidedAt, rankLifecycleTerminal,
			voidedLine(inv, lifecycleActor("invoice.voided")))
	}
	if inv.UncollectibleAt != nil {
		// The amount written off is what the write-off's own audit row
		// recorded. Without that row, the amount still due is it — unless
		// the invoice was paid since, when nothing on record says it.
		var writtenOff *int64
		if e, ok := lifecycle["invoice.marked_uncollectible"]; ok {
			if n, ok := metaNumber(e.Metadata, "amount_due_cents"); ok {
				writtenOff = &n
			}
		}
		if writtenOff == nil && inv.PaidAt == nil {
			n := inv.AmountDueCents
			writtenOff = &n
		}
		addLifecycle("uncollectible", "invoice.marked_uncollectible", *inv.UncollectibleAt, rankLifecycleTerminal,
			uncollectibleLine(inv, writtenOff, writtenOffByRecovery, lifecycleActor("invoice.marked_uncollectible")))
	}
	// Each issued credit note's audit trail, read once: the paid row and the
	// credit-note rows both use it.
	cnAudit := map[string][]domain.AuditEntry{}
	for _, cn := range cns {
		if cn.Status == domain.CreditNoteIssued && cn.IssuedAt != nil {
			cnAudit[cn.ID] = auditRows("credit_note", cn.ID)
		}
	}
	if inv.PaidAt != nil {
		// A credit note that left nothing due marked the invoice paid when
		// its issue row says so (ADR-061 amendment 2026-10-19): the paid row
		// names it, and whoever issued it, instead of the failed retries.
		var byNote *activity.Part
		var byNoteActor *activity.Actor
		for _, cn := range cns {
			for _, e := range cnAudit[cn.ID] {
				if e.Action == "credit_note.issued" && e.Metadata["marked_invoice_paid"] == true {
					link := activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)
					byNote = &link
					ec := e
					byNoteActor = actorFrom(&ec)
				}
			}
		}
		// "After N retries" when payment recovery was running — NOT on a
		// bad-debt recovery. A written-off invoice's retries all FAILED —
		// that is why it was written off — so crediting a later payment to
		// them would show the count of failures as the cause of success.
		// The write-off stamp is the discriminator: it is set only on
		// invoices whose collection was abandoned, and it survives the
		// recovery.
		retries := 0
		if inv.UncollectibleAt == nil && byNote == nil {
			retries = maxAttemptCount
		}
		var note string
		if e, ok := lifecycle["invoice.paid"]; ok {
			note, _ = e.Metadata["note"].(string)
		}
		actor := lifecycleActor("invoice.paid")
		if actor == nil {
			actor = byNoteActor
		}
		rank := rankLifecycleTerminal
		if byNote != nil {
			rank = rankPaidByNote
		}
		i := addLifecycle("paid", "invoice.paid", *inv.PaidAt, rank,
			paidLine(inv, retries, note, actor, byNote))
		events[i].AttemptCount = retries
		if grant != nil {
			addLifecycle("credit_added", "credit.added", *inv.PaidAt, rankCreditAdded,
				creditAddedLine(grant.cents, inv.Currency, grant.expiresAt))
		}
	}

	// Credit-note rows. The settlement waterfall on the page already shows
	// credit notes channel-by-channel; these rows give the SAME facts a
	// place in the chronology. There is one timeline (ADR-104): every CN
	// row sorts by its issued_at.
	cnLinks := map[string]activity.Part{}
	for _, cn := range cns {
		if cn.CreditNoteNumber != "" {
			cnLinks[cn.CreditNoteNumber] = activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)
		}
		if cn.Status != domain.CreditNoteIssued || cn.IssuedAt == nil {
			continue
		}
		// The issue row is written in the Issue transaction (ADR-090), so
		// every issued note has one: it names who issued it. A failed card
		// refund's provider reason is on its refund_status_changed row.
		var issuedBy, markedBy *activity.Actor
		var refundFailure string
		var marked *domain.AuditEntry
		for _, e := range cnAudit[cn.ID] {
			switch {
			case e.Action == "credit_note.issued" && issuedBy == nil:
				ec := e
				issuedBy = actorFrom(&ec)
			case refundFailure == "" && e.Metadata["action"] == "refund_status_changed" && e.Metadata["refund_status"] == string(domain.RefundFailed):
				refundFailure, _ = e.Metadata["provider_failure_reason"].(string)
			case marked == nil && e.Metadata["action"] == "refund_returned_another_way":
				ec := e
				marked, markedBy = &ec, actorFrom(&ec)
			}
		}
		// A failed card refund marked as returned another way moved to
		// out_of_band. Its note's row stays as it was issued, with the card
		// part and its failure, read back from the mark's row, and the mark
		// gets a row of its own.
		asIssued := cn
		var markedCents int64
		if marked != nil {
			markedCents, _ = metaNumber(marked.Metadata, "refund_amount_cents")
			asIssued.RefundAmountCents, asIssued.OutOfBandAmountCents = markedCents, cn.OutOfBandAmountCents-markedCents
			asIssued.RefundStatus = domain.RefundFailed
		}
		events = append(events, TimelineEvent{
			ID:        "cn:" + cn.ID,
			Timestamp: cn.IssuedAt.Format(time.RFC3339),
			sortAt:    *cn.IssuedAt,
			tieRank:   rankCreditNote,
			Source:    "credit_note",
			EventType: "credit_note.issued",
			Line:      creditNoteLine(asIssued, issuedBy, refundFailure),
		})
		if cn.ReturnedAnotherWayAt != nil {
			events = append(events, TimelineEvent{
				ID:        "cn_returned:" + cn.ID,
				Timestamp: cn.ReturnedAnotherWayAt.Format(time.RFC3339),
				sortAt:    *cn.ReturnedAnotherWayAt,
				tieRank:   rankCreditNote,
				Source:    "credit_note",
				EventType: "credit_note.refund_returned_another_way",
				Line:      refundReturnedAnotherWayLine(cn, markedCents, markedBy),
			})
		}
	}

	// Customer-notification email rows: the durable trace that the
	// customer was told.
	for _, evt := range emails {
		var cnLink *activity.Part
		if evt.EmailType == "credit_note" && evt.CreditNoteNumber != "" {
			p, ok := cnLinks[evt.CreditNoteNumber]
			if !ok {
				p = activity.T(evt.CreditNoteNumber)
			}
			cnLink = &p
		}
		line, ok := emailLine(evt, cnLink)
		if !ok {
			continue
		}
		events = append(events, TimelineEvent{
			ID:        "email:" + evt.ID,
			Timestamp: evt.EffectiveAt.Format(time.RFC3339),
			sortAt:    evt.EffectiveAt,
			tieRank:   rankEmail,
			Source:    "email",
			EventType: "email." + evt.EmailType,
			Line:      line,
		})
	}

	// Payment-recovery rows, with the invoice page's folds: a row the
	// invoice's own lifecycle row already tells is left out.
	events = append(events, recoveryRows(recoveryRowsInput{
		inv: inv, runs: dunningRuns, reminders: reminderByAttempt, escalation: escalationEmail, sub: sub,
		resolvedBy: func(runID string) *activity.Actor { return resolvedByIn(auditRows("dunning_run", runID)) },
		fold:       true,
	})...)

	// Card disputes: an opened row at Stripe's creation time, and a closed
	// row once Stripe closes it.
	if derr == nil {
		events = append(events, disputeTimelineEvents(disputes)...)
	}

	// Refunds made in Stripe that no credit note records: one row at
	// Stripe's own time. A recorded one shows as its credit note's row.
	if srerr == nil {
		events = append(events, stripeRefundTimelineEvents(stripeRefunds)...)
	}

	// Payments render from ONE owner: the charge-attempt facts (ADR-103).
	// A dunning row that already carries the attempt's PaymentIntent
	// absorbs it (the campaign row is the richer telling of the same
	// charge) — an EXACT id match. Everything else renders as its own row.
	if aerr == nil {
		events = renderChargeAttempts(events, attempts, inv)
	}

	for i := range events {
		events[i].fillFromLine()
	}

	// Full-precision ascending with CAUSAL tie ranks — see
	// sortInvoiceTimeline.
	sortInvoiceTimeline(events)

	respond.JSON(w, r, http.StatusOK, map[string]any{"events": events, "degraded": degraded, "truncated": truncated})
}

// subscriptionLink is the link part to the invoice's subscription, or nil
// when it has none, no labeler is wired, or the subscription is gone. A
// failed lookup draws no link: the row still says everything else.
func (h *Handler) subscriptionLink(ctx context.Context, tenantID string, inv domain.Invoice) *activity.Part {
	if inv.SubscriptionID == "" || h.subscriptions == nil {
		return nil
	}
	label, err := h.subscriptions.SubscriptionLabel(ctx, tenantID, inv.SubscriptionID)
	if err != nil {
		if !errors.Is(err, errs.ErrNotFound) {
			slog.WarnContext(ctx, "payment timeline: subscription label lookup failed; rows carry no subscription link",
				"invoice_id", inv.ID, "subscription_id", inv.SubscriptionID, "error", err)
		}
		return nil
	}
	if label == "" {
		label = inv.SubscriptionID
	}
	p := activity.L(activity.LinkSubscription, inv.SubscriptionID, label)
	return &p
}

// disputeTimelineEvents renders each dispute as the rows it has earned so
// far: "Payment disputed" when Stripe opened it, and "Dispute closed" with
// its outcome once Stripe closed it.
func disputeTimelineEvents(disputes []domain.InvoiceDispute) []TimelineEvent {
	var out []TimelineEvent
	for _, d := range disputes {
		opened, closed := disputeLines(d)
		out = append(out, TimelineEvent{
			ID:              "dispute:opened:" + d.ID,
			Timestamp:       d.OpenedAt.Format(time.RFC3339),
			sortAt:          d.OpenedAt,
			tieRank:         rankDisputeOpened,
			Source:          "dispute",
			EventType:       domain.EventPaymentDisputeOpened,
			PaymentIntentID: d.StripePaymentIntentID,
			Line:            opened,
		})
		if closed == nil {
			continue
		}
		out = append(out, TimelineEvent{
			ID:              "dispute:closed:" + d.ID,
			Timestamp:       d.ClosedAt.Format(time.RFC3339),
			sortAt:          *d.ClosedAt,
			tieRank:         rankDisputeClosed,
			Source:          "dispute",
			EventType:       domain.EventPaymentDisputeClosed,
			PaymentIntentID: d.StripePaymentIntentID,
			Line:            *closed,
		})
	}
	return out
}

// stripeRefundTimelineEvents renders each refund made in Stripe that no
// credit note records as one row at the refund's creation time, a
// real-world Stripe instant.
func stripeRefundTimelineEvents(refunds []domain.InvoiceStripeRefund) []TimelineEvent {
	var out []TimelineEvent
	for _, r := range refunds {
		if r.Outcome == domain.StripeRefundRecordedAsCreditNote {
			continue
		}
		out = append(out, TimelineEvent{
			ID:              "stripe_refund:" + r.ID,
			Timestamp:       r.RefundCreatedAt.Format(time.RFC3339),
			sortAt:          r.RefundCreatedAt,
			tieRank:         rankStripeRefund,
			Source:          "stripe_refund",
			EventType:       domain.EventPaymentRefundedInStripe,
			PaymentIntentID: r.StripePaymentIntentID,
			Line:            stripeRefundLine(r),
		})
	}
	return out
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

// recordDisputeLoss writes the credit note of a lost dispute on a top-up's
// own payment that Hardcount could not write as the loss arrived. No body.
func (h *Handler) recordDisputeLoss(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	d, err := h.svc.RecordDisputeLoss(r.Context(), tenantID, chi.URLParam(r, "id"), chi.URLParam(r, "dispute_id"))
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "dispute")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "dispute")
		return
	}
	respond.JSON(w, r, http.StatusOK, d)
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
	bt, ci, cnInfos := BuildPDFContext(r.Context(), h.customers, h.settings, h.pdfCreditNotes, tenantID, inv)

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
