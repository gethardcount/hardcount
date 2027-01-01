package customer

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// AuditLogger writes an audit row after a change has committed. *audit.Logger
// implements it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

type Handler struct {
	svc         *Service
	auditLogger AuditLogger
	costSvc     CostDashboardService
	sentEmails  SentEmailsLister
	// purchases and purchaseLimit let a customer buy credit from their cost
	// page (SetPurchases).
	purchases     TopupStarter
	purchaseLimit KeyLimiter
	// apiBaseURL is where the API is reached, for public_url in the answer to
	// a new cost-page link. When empty, public_url is a path.
	apiBaseURL string
	// creditPageBaseURL is where the customer's pages are
	// (HOSTED_INVOICE_BASE_URL), for page_url in the same answer. When empty,
	// page_url is a path.
	creditPageBaseURL string
}

// SentEmailRow is one email in GET /v1/customers/{id}/sent-emails.
type SentEmailRow struct {
	ID            string  `json:"id"`
	EmailType     string  `json:"email_type"`
	Recipient     string  `json:"recipient"`
	Status        string  `json:"status"`
	InvoiceNumber string  `json:"invoice_number,omitempty"`
	LastError     string  `json:"last_error,omitempty"`
	CreatedAt     string  `json:"created_at"`
	DispatchedAt  *string `json:"dispatched_at,omitempty"`
	// Line is the email in the words of the activity list, as on the invoice
	// page (ADR-128). Its time is when the email's action happened.
	Line *activity.Line `json:"line,omitempty"`
}

// SentEmailsLister returns the emails to a customer in the last 30 days, the
// newest first. *email.OutboxStore implements it.
type SentEmailsLister interface {
	ListByCustomer(ctx context.Context, tenantID, customerID string) ([]domain.CustomerEmail, error)
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger sets the audit logger. It records a change to a customer or
// their billing profile, and a new link to the cost page, without its token.
func (h *Handler) SetAuditLogger(l AuditLogger) {
	h.auditLogger = l
}

// SetAPIBaseURL sets where the API is reached (apiBaseURL).
func (h *Handler) SetAPIBaseURL(u string) {
	h.apiBaseURL = u
}

// SetCreditPageBaseURL sets where the customer's pages are
// (creditPageBaseURL).
func (h *Handler) SetCreditPageBaseURL(u string) {
	h.creditPageBaseURL = u
}

// SetSentEmailsLister sets what GET /v1/customers/{id}/sent-emails reads.
func (h *Handler) SetSentEmailsLister(l SentEmailsLister) {
	h.sentEmails = l
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/{id}", h.get)
	r.Patch("/{id}", h.update)
	r.Route("/{id}/billing-profile", func(r chi.Router) {
		r.Put("/", h.upsertBillingProfile)
		r.Get("/", h.getBillingProfile)
	})
	r.Post("/{id}/rotate-cost-dashboard-token", h.rotateCostDashboardToken)
	r.Get("/{id}/sent-emails", h.listSentEmails)
	return r
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	customer, err := h.svc.Create(r.Context(), tenantID, input)
	if err != nil {
		// A create waits while someone changes the plan, and can lose a
		// deadlock. Answer that with 409, so that the caller tries again. It
		// is one transaction, so nothing was saved (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "customer")
		return
	}

	respond.JSON(w, http.StatusCreated, customer)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// Other lists use ids to read the names of exactly the customers that they
	// show.
	var ids []string
	if raw := strings.TrimSpace(r.URL.Query().Get("ids")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}

	// Refuse an unknown sort or dir with a 422. Falling back to the default
	// order would hide the mistake.
	if err := customerSort.Validate(r.URL.Query().Get("sort"), r.URL.Query().Get("dir")); err != nil {
		respond.FromError(w, r, err, "customer")
		return
	}
	status, ok := respond.ParseFilter(w, r, "status", domain.CustomerStatusActive, domain.CustomerStatusArchived)
	if !ok {
		return
	}
	plan, ok := respond.ParseFilter(w, r, "plan", "none")
	if !ok {
		return
	}
	billing, ok := respond.ParseFilter(w, r, "billing", "failing")
	if !ok {
		return
	}

	filter := ListFilter{
		TenantID:   tenantID,
		Status:     string(status),
		ExternalID: r.URL.Query().Get("external_id"),
		Search:     strings.TrimSpace(r.URL.Query().Get("search")),
		IDs:        ids,
		NoPlan:     plan == "none",
		Failing:    billing == "failing",
		Limit:      page.Limit,
		Offset:     page.Offset,
		Sort:       r.URL.Query().Get("sort"),
		SortDir:    r.URL.Query().Get("dir"),
	}

	customers, total, err := h.svc.List(r.Context(), filter)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list customers", "error", err)
		return
	}

	if customers == nil {
		customers = []domain.Customer{}
	}

	respond.List(w, customers, total)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	customer, err := h.svc.Get(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "customer")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get customer", "error", err)
		return
	}

	respond.JSON(w, http.StatusOK, customer)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input UpdateInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	customer, err := h.svc.Update(r.Context(), tenantID, id, input)
	if err != nil {
		// Answer a lost deadlock or an ended lock wait with 409, so that the
		// caller tries again. The update is one transaction, so nothing was
		// saved. The copy to Stripe comes after it and only logs an error
		// (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "customer")
		return
	}

	// Someone may ask who changed this customer. A new email address can keep
	// invoices from arriving.
	meta := map[string]any{}
	if input.DisplayName != "" {
		meta["display_name"] = input.DisplayName
	}
	// Record that the email changed, but not the address. An audit row cannot
	// be deleted, so the address would stay when the customer's data is
	// erased.
	if input.Email != "" {
		meta["email_changed"] = true
	}
	if input.Status != "" {
		meta["status"] = input.Status
	}
	// As with the email, record no address, only how many there are.
	if input.AdditionalEmails != nil {
		meta["additional_emails_changed"] = true
		meta["additional_emails_count"] = len(customer.AdditionalEmails)
	}
	if input.StopWhenCreditRunsOut != nil {
		meta["stop_when_credit_runs_out"] = customer.StopWhenCreditRunsOut
	}
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "customer", customer.ID, customer.DisplayName, meta)

	respond.JSON(w, http.StatusOK, customer)
}

func (h *Handler) upsertBillingProfile(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "id")

	// Refuse unknown fields. An ignored `tax_exempt` would tax a customer who
	// is exempt. Fields that the server sets are refused by name.
	var bp domain.CustomerBillingProfile
	if !respond.DecodeStrict(w, r, &bp,
		respond.ReadOnly("customer_id", "tenant_id", "profile_status", "created_at", "updated_at")) {
		return
	}
	bp.CustomerID = customerID

	profile, err := h.svc.UpsertBillingProfile(r.Context(), tenantID, bp)
	if err != nil {
		// A lost deadlock or an ended lock wait is a 409, as in the customer
		// update.
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "billing profile")
		return
	}

	// The billing profile decides the tax on every later invoice, so a wrong
	// tax line is often explained by this row.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "customer", customerID, profile.LegalName, map[string]any{
		"action":     "billing_profile_upserted",
		"tax_status": string(profile.TaxStatus),
		// Record only whether there is a tax ID. It can identify a person, and
		// an audit row cannot be deleted.
		"tax_id_set": profile.TaxID != "",
		"country":    profile.Country,
	})

	respond.JSON(w, http.StatusOK, profile)
}

func (h *Handler) getBillingProfile(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "id")

	profile, err := h.svc.GetBillingProfile(r.Context(), tenantID, customerID)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "billing profile")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get billing profile", "error", err)
		return
	}

	respond.JSON(w, http.StatusOK, profile)
}

// rotateCostDashboardToken gives the customer a new link to their cost page.
// The old link stops working at once, because a new one is asked for when the
// old one has leaked.
//
// The answer has the token, public_url (the JSON address) and page_url (the
// page). The audit row does not hold the token.
func (h *Handler) rotateCostDashboardToken(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		respond.BadRequest(w, r, "missing customer id")
		return
	}

	token, err := h.svc.RotateCostDashboardToken(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "customer")
		return
	}

	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRotate, "customer", id, "", map[string]any{
		"surface": "cost_dashboard_token",
	})

	publicURL := "/v1/public/cost-dashboard/" + token
	if h.apiBaseURL != "" {
		if publicURL, err = weblink.Build(h.apiBaseURL, nil, publicURL); err != nil {
			respond.FromError(w, r, err, "customer")
			return
		}
	}

	pageURL := "/credit/" + token
	if h.creditPageBaseURL != "" {
		if pageURL, err = weblink.Build(h.creditPageBaseURL, nil, pageURL); err != nil {
			respond.FromError(w, r, err, "customer")
			return
		}
	}

	respond.JSON(w, http.StatusOK, map[string]string{
		"token":      token,
		"public_url": publicURL,
		"page_url":   pageURL,
	})
}

// listSentEmails returns the emails to a customer in the last 30 days, the
// newest first.
func (h *Handler) listSentEmails(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		respond.BadRequest(w, r, "missing customer id")
		return
	}
	// Without this read, an unknown customer would get an empty list instead
	// of a 404.
	if _, err := h.svc.Get(r.Context(), tenantID, id); err != nil {
		respond.FromError(w, r, err, "customer")
		return
	}

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	// The list is short, so read all of it and cut the page here.
	rows, err := h.sentEmails.ListByCustomer(r.Context(), tenantID, id)
	if err != nil {
		slog.ErrorContext(r.Context(), "list sent emails", "customer_id", id, "error", err)
		respond.InternalError(w, r)
		return
	}

	out := make([]SentEmailRow, 0, len(rows))
	for _, row := range rows {
		view := SentEmailRow{
			ID:            row.ID,
			EmailType:     row.EmailType,
			Recipient:     row.To,
			Status:        row.Status,
			InvoiceNumber: row.InvoiceNumber,
			LastError:     row.LastError,
			CreatedAt:     row.CreatedAt.Format(time.RFC3339),
		}
		if row.DispatchedAt != nil {
			d := row.DispatchedAt.Format(time.RFC3339)
			view.DispatchedAt = &d
		}
		if l, ok := sentEmailLine(row); ok {
			view.Line = &l
		} else {
			// Every listed email type has a name
			// (TestSentEmailLines_NoFallback), so this happens only when a new
			// type was added without one.
			slog.WarnContext(r.Context(), "list sent emails: email type has no activity words", "email_type", row.EmailType, "outbox_id", row.ID)
		}
		out = append(out, view)
	}
	respond.List(w, respond.Window(out, page), len(out))
}

// sentEmailLine returns an email in the words of the activity list (ADR-128).
// It names the invoice, and the credit note if the email sent one. ok is false
// for an email type that is not shown.
func sentEmailLine(row domain.CustomerEmail) (activity.Line, bool) {
	e := activity.Email{
		Type: row.EmailType, Status: row.Status,
		SendFailure: row.SendFailure, SkipReason: row.SkipReason, Trigger: row.Trigger, To: row.To,
	}
	var about []activity.Segment
	switch {
	case row.InvoiceNumber != "":
		about = append(about, activity.Segment{reference(activity.LinkInvoice, row.InvoiceID, row.InvoiceNumber)})
	case row.EmailType == "topup_offer" && row.InvoiceID != "":
		// The top-up had no number when the offer was sent. The invoice list
		// names such a top-up the same way.
		about = append(about, activity.Segment{activity.L(activity.LinkInvoice, row.InvoiceID, "Prepaid credit")})
	}
	if row.EmailType == "credit_note" && row.CreditNoteNumber != "" {
		about = append(about, activity.Segment{reference(activity.LinkCreditNote, row.CreditNoteID, row.CreditNoteNumber)})
	}
	l, ok := activity.EmailLine(e, about...)
	if !ok {
		return activity.Line{}, false
	}
	l.ID = "email:" + row.ID
	return activity.Stamp(l, row.EffectiveAt), true
}

// reference names an object, with a link if its ID is known. Without an ID it
// is plain text, so that no link is guessed.
func reference(kind activity.LinkKind, id, label string) activity.Part {
	if id == "" {
		return activity.T(label)
	}
	return activity.L(kind, id, label)
}

// publicCostDashboard returns the cost page of the customer behind the token.
// Nobody signs in; the token is the secret. An unknown token gets a 401.
//
// The answer must not hold the customer's email, name, external_id, metadata
// or billing profile. A link can be passed on, so it holds only what was used,
// what it costs, the credit, and what the customer can buy.
func (h *Handler) publicCostDashboard(w http.ResponseWriter, r *http.Request) {
	token, ok := costDashboardToken(w, r)
	if !ok {
		return
	}
	proj, err := h.costSvc.GetByToken(r.Context(), token)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.Unauthorized(w, r, "invalid cost-dashboard token")
			return
		}
		respond.FromError(w, r, err, "cost_dashboard")
		return
	}
	respond.JSON(w, http.StatusOK, proj)
}

// costDashboardToken returns the token in the path. It answers 401 if the
// value cannot be one.
func costDashboardToken(w http.ResponseWriter, r *http.Request) (string, bool) {
	token := strings.TrimSpace(chi.URLParam(r, "token"))
	if token == "" || !strings.HasPrefix(token, costDashboardTokenPrefix) {
		respond.Unauthorized(w, r, "invalid cost-dashboard token")
		return "", false
	}
	return token, true
}

// SetCostDashboardService sets what the cost page is read from.
func (h *Handler) SetCostDashboardService(s CostDashboardService) {
	h.costSvc = s
}

// PublicCostDashboardRoutes returns the routes of the cost page, which need no
// sign-in. They must be mounted where requests are limited by address
// (mw.LimitByAddress).
func (h *Handler) PublicCostDashboardRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/{token}", h.publicCostDashboard)
	r.Post("/{token}/topups", h.startPurchase)
	return r
}

// CostDashboardService returns the cost page for a token.
type CostDashboardService interface {
	GetByToken(ctx context.Context, token string) (any, error)
}
