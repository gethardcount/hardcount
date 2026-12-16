package creditnote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// CustomerGetter resolves customer IDs to display names and billing profiles
// for the Bill-To block on the credit note PDF.
type CustomerGetter interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// SettingsGetter reads tenant settings for the company header on the PDF.
type SettingsGetter interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// InvoiceGetter reads the invoice a credit note was issued against. The note's
// PDF prints the invoice's number, date and tax. For a reverse-charged invoice
// it also reads the invoice's lines: a line taxed in India picks the GST
// sentence.
type InvoiceGetter interface {
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)
}

// HandlerDeps bundles the PDF-only dependencies so the constructor stays
// small and callers can omit the block when they only need the JSON API.
type HandlerDeps struct {
	Customers CustomerGetter
	Settings  SettingsGetter
	Invoices  InvoiceGetter
}

// EmailSender enqueues the credit-note document email (ADR-082 rider).
// Satisfied by *email.OutboxSender.
type EmailSender interface {
	SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, creditTakenBackCents int64, returnedByBank bool, currency string, pdfBytes []byte) error
}

type Handler struct {
	svc         *Service
	customers   CustomerGetter
	settings    SettingsGetter
	invoices    InvoiceGetter
	emailSender EmailSender
	auditLogger *audit.Logger
	// emailConfigured is whether this server can send email (SMTP_HOST
	// set). Zero value refuses the send with 409 email_not_configured.
	emailConfigured bool
}

func NewHandler(svc *Service, deps HandlerDeps) *Handler {
	return &Handler{
		svc:       svc,
		customers: deps.Customers,
		settings:  deps.Settings,
		invoices:  deps.Invoices,
	}
}

// SetAuditLogger configures audit logging for financial operations.
func (h *Handler) SetAuditLogger(l *audit.Logger) { h.auditLogger = l }

// SetEmailSender wires the outbox-backed CN email path. Without it the
// send endpoint returns 503 email-not-configured semantics (loud, not
// silent).
func (h *Handler) SetEmailSender(s EmailSender) { h.emailSender = s }

// SetEmailConfigured records whether this server can send email
// (email.Sender.IsConfigured at boot). Sends are queued, so without this
// gate a server with no SMTP answered "sent" for an email that then failed.
func (h *Handler) SetEmailConfigured(configured bool) { h.emailConfigured = configured }

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/stats", h.stats)
	r.Get("/{id}", h.get)
	r.Get("/{id}/pdf", h.downloadPDF)
	r.Post("/{id}/retry-refund", h.retryRefund)
	r.Post("/{id}/mark-returned-another-way", h.markReturnedAnotherWay)
	r.Post("/{id}/attach-stripe-refund", h.attachStripeRefund)
	r.Post("/{id}/send", h.sendEmail)
	return r
}

// CreateRequest is CreateInput plus the ADR-080 commit-relief block and the
// retired auto_issue. The two shapes are mutually exclusive: commit_relief
// refunds a top-up's unused credit (its line is built by the server);
// stripe_refund_id records a refund made in Stripe.
type CreateRequest struct {
	CreateInput
	CommitRelief *CommitReliefInput `json:"commit_relief,omitempty"`
	// AutoIssue is decoded so that DecodeStrict does not refuse a client that
	// still sends auto_issue. true asks for what every note does and is
	// accepted; false is refused in create, because every credit note is
	// issued when it is made. The API no longer lists it.
	AutoIssue *bool `json:"auto_issue,omitempty"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var req CreateRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.AutoIssue != nil && !*req.AutoIssue {
		respond.ValidationField(w, r, "auto_issue", "auto_issue can't be false: a credit note is issued when it is made, so it can't be left a draft. Leave auto_issue out.")
		return
	}

	if req.CommitRelief != nil {
		if len(req.Lines) > 0 {
			respond.Validation(w, r, "commit_relief can't be sent with lines, because a refund of unused credit builds its own line; send commit_relief alone.")
			return
		}
		if req.StripeRefundID != "" {
			respond.ValidationField(w, r, "stripe_refund_id", "stripe_refund_id can't be sent with commit_relief; to record a refund made in Stripe on a top-up, send stripe_refund_id without commit_relief: its credit note takes back what is left unused of the credit that refund paid for.")
			return
		}
		if req.CreditAmountCents > 0 {
			respond.Validation(w, r, "credit_amount_cents can't be sent with commit_relief, because paying the refund into the credit balance would give back the credit it takes; use refund_amount_cents or out_of_band_amount_cents inside commit_relief.")
			return
		}
		// The relief's split lives inside commit_relief. At the top level it
		// was ignored and the relief defaulted to a full card refund, so a
		// dispute-loss relief meant as out_of_band paid the customer twice.
		for _, f := range []struct {
			name string
			set  bool
		}{
			{"refund_amount_cents", req.RefundAmountCents != 0},
			{"out_of_band_amount_cents", req.OutOfBandAmountCents != 0},
			{"refund_type", req.RefundType != ""},
		} {
			if f.set {
				respond.ValidationField(w, r, f.name, f.name+" goes inside commit_relief, for example {\"commit_relief\": {\"retire_all\": true, \"out_of_band_amount_cents\": 5000}}.")
				return
			}
		}
		relief := *req.CommitRelief
		if relief.InvoiceID == "" {
			relief.InvoiceID = req.InvoiceID
		}
		if relief.Reason == "" {
			relief.Reason = req.Reason
		}
		cn, err := h.svc.CreateAndIssueCommitRelief(r.Context(), tenantID, relief)
		if err != nil {
			respond.FromError(w, r, err, "credit_note")
			return
		}
		respond.JSON(w, r, http.StatusCreated, cn)
		return
	}

	// A note that records a refund made in Stripe, issued in the transaction
	// that creates it. The tax reversal after that commit runs on a ctx the
	// client cannot cancel, so a disconnect cannot cut it short.
	ctx, cancel := run.Detach(r.Context(), stepsBudget)
	defer cancel()
	cn, err := h.svc.Create(ctx, tenantID, req.CreateInput)
	if err != nil {
		respond.FromError(w, r, err, "credit_note")
		return
	}
	respond.JSON(w, r, http.StatusCreated, cn)
}

// AttachStripeRefundRequest is the body of
// POST /v1/credit-notes/{id}/attach-stripe-refund.
type AttachStripeRefundRequest struct {
	StripeRefundID string `json:"stripe_refund_id"`
}

// attachStripeRefund makes a refund made in Stripe the card refund of an
// issued credit note whose own refund failed (ADR-134). The audit row is
// written in the attach's transaction.
func (h *Handler) attachStripeRefund(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	var body AttachStripeRefundRequest
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	cn, err := h.svc.AttachStripeRefund(r.Context(), tenantID, id, body.StripeRefundID)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "credit_note")
		return
	}
	respond.JSON(w, r, http.StatusOK, cn)
}

func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	st, err := h.svc.Stats(r.Context(), auth.TenantID(r.Context()))
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "credit note stats", "error", err)
		return
	}
	respond.JSON(w, r, http.StatusOK, st)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	// ?sort and ?dir are a closed set (creditNoteSort): anything else is a 422
	// naming the allowed values, not the default order without a word.
	if err := creditNoteSort.Validate(r.URL.Query().Get("sort"), r.URL.Query().Get("dir")); err != nil {
		respond.FromError(w, r, err, "credit_note")
		return
	}
	status, ok := respond.ParseFilter(w, r, "status", domain.CreditNoteIssued, domain.CreditNoteVoided)
	if !ok {
		return
	}
	refundStatus, ok := respond.ParseFilter(w, r, "refund_status", string(domain.RefundNone), string(domain.RefundPending),
		string(domain.RefundSucceeded), string(domain.RefundFailed), string(domain.RefundUnknown), RefundNeedsAttention)
	if !ok {
		return
	}
	filter := ListFilter{
		TenantID:     tenantID,
		InvoiceID:    r.URL.Query().Get("invoice_id"),
		CustomerID:   r.URL.Query().Get("customer_id"),
		Status:       string(status),
		RefundStatus: refundStatus,
		Limit:        page.Limit,
		Offset:       page.Offset,
		Sort:         r.URL.Query().Get("sort"),
		SortDir:      r.URL.Query().Get("dir"),
	}
	cns, err := h.svc.List(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list credit notes", "error", err)
		return
	}
	total, err := h.svc.Count(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "count credit notes", "error", err)
		return
	}
	respond.List(w, r, cns, total)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	cn, err := h.svc.Get(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	respond.JSON(w, r, http.StatusOK, cn)
}

// markReturnedAnotherWay ends a failed card refund: the customer has the money
// by another way than Stripe. The audit row rides the service's transaction.
func (h *Handler) markReturnedAnotherWay(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	cn, err := h.svc.MarkRefundReturnedAnotherWay(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"))
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "credit_note")
		return
	}
	respond.JSON(w, r, http.StatusOK, cn)
}

// retryRefund re-attempts the Stripe refund leg of an issued CN whose
// refund_status is failed, unknown, pending or none. Operator-triggered via
// dashboard when the CN was issued during a Stripe outage / before Stripe was
// connected. Svc.RetryRefund looks for the refund at Stripe before any
// create, so retries converge (see its contract).
func (h *Handler) retryRefund(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	cn, err := h.svc.RetryRefund(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "credit_note")
		return
	}

	// ADR-090: the operator retry rides its own persist tx (svc.RetryRefund →
	// store UpdateRefundStatusAudited) and emits UNCONDITIONALLY — the
	// audit-worthy fact is the OPERATOR ACTION (a real cash-back request against
	// the customer's payment), not the state transition, so a converged re-drive
	// records a row carrying status_changed=false rather than staying silent.
	// The emission self-accounts for the request.

	respond.JSON(w, r, http.StatusOK, cn)
}

// assemblePDFContext gathers the Bill-To, company, and original-invoice
// blocks shared by the download and email paths — extracted (ADR-082)
// so the emailed document can never diverge from the downloaded one,
// the exact drift the invoice send path once had. A failed read of the
// invoice or its lines is an error: the note would print without its
// invoice's tax treatment.
func (h *Handler) assemblePDFContext(ctx context.Context, tenantID string, cn domain.CreditNote) (BillToInfo, CompanyInfo, OriginalInvoiceInfo, error) {
	// The bill-to and supplier blocks come from pdfdoc.ReadParties. A note
	// voided before it was issued, or one issued before migration 0177, has
	// no copies, so it prints live rows.
	p := pdfdoc.ReadParties(ctx, h.customers, h.settings, tenantID, cn.CustomerID, cn.BillToSnapshot, cn.SupplierSnapshot)
	bt := BillToInfo{
		Name:         p.BillTo.Name(),
		Email:        p.BillTo.Email,
		AddressLine1: p.BillTo.AddressLine1,
		AddressLine2: p.BillTo.AddressLine2,
		City:         p.BillTo.City,
		State:        p.BillTo.State,
		PostalCode:   p.BillTo.PostalCode,
		Country:      p.BillTo.Country,
		TaxID:        p.BillTo.TaxID,
	}
	var ci CompanyInfo
	if s := p.Supplier; s != nil {
		ci = CompanyInfo{
			Name:         s.Name,
			Email:        s.Email,
			Phone:        s.Phone,
			AddressLine1: s.AddressLine1,
			AddressLine2: s.AddressLine2,
			City:         s.City,
			State:        s.State,
			PostalCode:   s.PostalCode,
			Country:      s.Country,
			TaxID:        s.TaxID,
		}
	}
	// The support URL is branding, so it is the current setting even when the
	// supplier block is the issue-time copy.
	if p.Settings != nil {
		ci.SupportURL = p.Settings.SupportURL
	}

	// Original invoice reference. Every production handler has an invoice
	// getter (api/wire.go); a test may build one without it.
	var orig OriginalInvoiceInfo
	if h.invoices != nil {
		inv, err := h.invoices.Get(ctx, tenantID, cn.InvoiceID)
		if err != nil {
			return BillToInfo{}, CompanyInfo{}, OriginalInvoiceInfo{}, fmt.Errorf("read the credit note's invoice: %w", err)
		}
		orig = OriginalInvoiceInfo{
			Number:          inv.InvoiceNumber,
			IssuedAt:        inv.IssuedAt,
			Currency:        inv.Currency,
			BillingTimezone: inv.BillingTimezone,
			TaxCountry:      inv.TaxCountry,
			TaxName:         inv.TaxName,
			TaxRate:         inv.TaxRate,
			ExemptReason:    inv.TaxExemptReason,
		}
		if inv.TaxReverseCharge {
			// Decided from the invoice's parties and lines, as on the
			// invoice. bt and ci above are the note's own copies, taken at
			// its issue, and may differ.
			lines, err := h.invoices.ListLineItems(ctx, tenantID, inv.ID)
			if err != nil {
				return BillToInfo{}, CompanyInfo{}, OriginalInvoiceInfo{}, fmt.Errorf("read the credit note's invoice lines: %w", err)
			}
			ip := pdfdoc.ReadParties(ctx, h.customers, h.settings, tenantID, inv.CustomerID, inv.BillToSnapshot, inv.SupplierSnapshot)
			var supplierCountry string
			if ip.Supplier != nil {
				supplierCountry = ip.Supplier.Country
			}
			orig.ReverseCharge = pdfdoc.ReverseChargeSentence(inv, supplierCountry, ip.BillTo.Country, lines)
		}
	}
	return bt, ci, orig, nil
}

func (h *Handler) downloadPDF(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	cn, items, err := h.svc.GetWithLineItems(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	bt, ci, orig, err := h.assemblePDFContext(r.Context(), tenantID, cn)
	if err != nil {
		slog.ErrorContext(r.Context(), "credit note pdf: read its invoice", "credit_note_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}
	pdfBytes, err := RenderPDF(r.Context(), cn, items, orig, bt, ci)
	if err != nil {
		slog.ErrorContext(r.Context(), "render credit note pdf", "credit_note_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}

	filename := cn.CreditNoteNumber
	if filename == "" {
		filename = cn.ID
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=\""+filename+".pdf\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

// SendEmailRequest is the POST /v1/credit-notes/{id}/send body.
type SendEmailRequest struct {
	Email string `json:"email"`
	// AdditionalEmails: tri-state override, same contract as the
	// invoice send (absent → customer's stored list; [] → primary
	// only; list → validated exact override).
	AdditionalEmails *[]string `json:"additional_emails,omitempty"`
}

// sendEmail emails the credit-note document with PDF attached (ADR-082
// rider: a note that moves money sends the customer its document).
// Issued-only: a voided note was retracted before it was issued.
func (h *Handler) sendEmail(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var body SendEmailRequest
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	if body.Email == "" {
		respond.ValidationField(w, r, "email", "email is required")
		return
	}
	if h.emailSender == nil {
		respond.FromError(w, r, errs.InvalidState("credit-note email is not configured on this deployment"), "credit_note_email")
		return
	}
	// The To address gets the same check as a customer's stored email.
	to, err := domain.ValidateEmail("email", body.Email)
	if err != nil {
		respond.FromError(w, r, err, "credit_note_email")
		return
	}

	cn, items, err := h.svc.GetWithLineItems(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "credit note")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	switch cn.Status {
	case domain.CreditNoteIssued:
		// sendable
	default:
		respond.Validation(w, r, "a voided credit note cannot be sent")
		return
	}
	if !h.emailConfigured {
		respond.FromError(w, r, errs.EmailNotConfigured(), "credit_note_email")
		return
	}

	// CC resolution (ADR-082 tri-state).
	var cc []string
	if body.AdditionalEmails != nil {
		cc, err = domain.NormalizeAdditionalEmails(*body.AdditionalEmails, to)
		if err != nil {
			respond.FromError(w, r, err, "credit_note_email")
			return
		}
	} else if h.customers != nil {
		cust, err := h.customers.Get(r.Context(), tenantID, cn.CustomerID)
		if err != nil {
			respond.FromError(w, r, fmt.Errorf("resolve customer additional emails: %w", err), "credit_note_email")
			return
		}
		for _, a := range cust.AdditionalEmails {
			if !strings.EqualFold(a, to) {
				cc = append(cc, a)
			}
		}
	}

	bt, ci, orig, err := h.assemblePDFContext(r.Context(), tenantID, cn)
	if err != nil {
		slog.ErrorContext(r.Context(), "credit note email: read its invoice", "credit_note_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}
	pdfBytes, err := RenderPDF(r.Context(), cn, items, orig, bt, ci)
	if err != nil {
		slog.ErrorContext(r.Context(), "render credit note pdf for email", "credit_note_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}

	if err := h.emailSender.SendCreditNote(r.Context(), tenantID, to, cc,
		bt.Name, cn.CreditNoteNumber, orig.Number, cn.TotalCents, cn.CommitRetiredCents, cn.ReturnedByBank, cn.Currency, pdfBytes); err != nil {
		respond.FromError(w, r, err, "credit_note_email")
		return
	}

	// Same GDPR convention as the invoice send: record THAT it was sent,
	// never the recipient addresses (audit_log is append-only).
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionSend, "credit_note", cn.ID, cn.CreditNoteNumber, map[string]any{
			"credit_note_number": cn.CreditNoteNumber,
			"invoice_id":         cn.InvoiceID,
			"customer_id":        cn.CustomerID,
		})
	}

	respond.JSON(w, r, http.StatusOK, map[string]string{"status": "sent"})
}
