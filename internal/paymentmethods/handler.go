package paymentmethods

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Handler serves an operator's view of a customer's saved cards, under
// /v1/customers/{customer_id}/payment-methods: list, set the default, remove,
// and send or copy a link to add one. The customer enters the card on Stripe's
// own page, so no card number reaches Hardcount.
type Handler struct {
	svc         *Service
	customers   CustomerReader
	emailer     SetupLinkEmailer
	auditLogger AuditLogger
	// emailConfigured is true when this server can send email (SMTP_HOST is
	// set).
	emailConfigured bool
}

// CustomerReader reads the customer, to check that they exist and for the
// email and name the setup link goes to. *customer.PostgresStore implements
// it.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

// SetupLinkEmailer emails a customer the link to add a card. With an empty
// operatorNote the email has a standard text. *email.Sender implements it.
type SetupLinkEmailer interface {
	SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error
}

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// SetCustomerReader sets where the customer is read from.
func (h *Handler) SetCustomerReader(c CustomerReader) { h.customers = c }

// SetEmailer sets what queues the setup-link email.
func (h *Handler) SetEmailer(e SetupLinkEmailer) { h.emailer = e }

// SetEmailConfigured says whether this server can send email. If not,
// send-setup-email answers 409 email_not_configured: the email would only wait
// in the queue and fail, and the operator would never know.
func (h *Handler) SetEmailConfigured(configured bool) { h.emailConfigured = configured }

// SetAuditLogger sets what records the operator's actions.
func (h *Handler) SetAuditLogger(a AuditLogger) { h.auditLogger = a }

// OperatorRoutes returns the routes. Mount them at
// /v1/customers/{customer_id}/payment-methods. None may take card details: the
// customer gives those to Stripe, which keeps card data, and the duties that
// come with it, away from every tenant.
func (h *Handler) OperatorRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.operatorList)
	r.Post("/{pmID}/default", h.operatorSetDefault)
	r.Delete("/{pmID}", h.operatorDetach)
	// Make a link to Stripe's page for adding a card, for the operator to
	// copy.
	r.Post("/setup-session", h.operatorCreateSetupSession)
	// Email that link to the customer's own address.
	r.Post("/send-setup-email", h.operatorSendSetupEmail)
	return r
}

// toResp returns a payment method as the API and the payment_method.* webhooks
// show it.
func toResp(pm PaymentMethod) domain.PaymentMethodView { return pm.View() }

type SetupSessionRequest struct {
	ReturnURL string `json:"return_url,omitempty"`
}

// SetupSessionResponse is the page at Stripe where the customer adds a card,
// and its session ID.
type SetupSessionResponse struct {
	URL       string `json:"url"`
	SessionID string `json:"session_id"`
}

// operatorIdentity returns the caller's tenant and the customer in the URL. ok
// is false when either is missing.
func operatorIdentity(r *http.Request) (tenantID, customerID string, ok bool) {
	tenantID = auth.TenantID(r.Context())
	customerID = chi.URLParam(r, "customer_id")
	return tenantID, customerID, tenantID != "" && customerID != ""
}

func (h *Handler) operatorList(w http.ResponseWriter, r *http.Request) {
	tenantID, customerID, ok := operatorIdentity(r)
	if !ok {
		respond.BadRequest(w, r, "missing tenant or customer id")
		return
	}
	// Check that the customer exists. For one who does not, the list would be
	// empty, which reads as "no cards saved".
	if _, err := h.customers.Get(r.Context(), tenantID, customerID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "customer")
			return
		}
		respond.InternalError(w, r)
		return
	}
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	pms, err := h.svc.List(r.Context(), tenantID, customerID)
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	out := make([]domain.PaymentMethodView, 0, len(pms))
	for _, pm := range pms {
		out = append(out, toResp(pm))
	}
	respond.List(w, respond.Window(out, page), len(out))
}

func (h *Handler) operatorSetDefault(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID, customerID, ok := operatorIdentity(r)
	if !ok {
		respond.BadRequest(w, r, "missing tenant or customer id")
		return
	}
	paymentMethodID := chi.URLParam(r, "pmID")
	if paymentMethodID == "" {
		respond.BadRequest(w, r, "missing payment method id")
		return
	}
	pm, err := h.svc.SetDefault(r.Context(), tenantID, customerID, paymentMethodID)
	if err != nil {
		respond.FromError(w, r, err, "payment_method")
		return
	}
	respond.JSON(w, http.StatusOK, toResp(pm))
}

func (h *Handler) operatorDetach(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID, customerID, ok := operatorIdentity(r)
	if !ok {
		respond.BadRequest(w, r, "missing tenant or customer id")
		return
	}
	paymentMethodID := chi.URLParam(r, "pmID")
	if paymentMethodID == "" {
		respond.BadRequest(w, r, "missing payment method id")
		return
	}
	pm, err := h.svc.Detach(r.Context(), tenantID, customerID, paymentMethodID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "payment_method")
			return
		}
		respond.InternalError(w, r)
		return
	}
	respond.JSON(w, http.StatusOK, toResp(pm))
}

// SendSetupEmailRequest is the body of send-setup-email. Note, when given,
// opens the email in the operator's own words, such as "Your card expired".
type SendSetupEmailRequest struct {
	Note string `json:"note,omitempty"`
}

// SendSetupEmailResponse says which address the link was sent to, so the
// operator can see it is the right one.
type SendSetupEmailResponse struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
}

// operatorSendSetupEmail makes a page at Stripe for adding a card and emails
// the customer the link. 202 means the email is queued; it is sent, and tried
// again, in the background.
//
// Before it makes the page it refuses, in this order:
//
//   - a bad body, or a note over 2,000 characters;
//   - an unknown customer: 404;
//   - a customer without an email: 422 missing_email;
//   - a server that cannot send email: 409 email_not_configured.
//
// If the email cannot be queued it answers 502 email_enqueue_failed, and no
// one uses the page.
func (h *Handler) operatorSendSetupEmail(w http.ResponseWriter, r *http.Request) {
	tenantID, customerID, ok := operatorIdentity(r)
	if !ok {
		respond.BadRequest(w, r, "missing tenant or customer id")
		return
	}
	var req SendSetupEmailRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}
	note := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(note) > 2000 {
		respond.Error(w, r, http.StatusUnprocessableEntity,
			"note_too_long", "note must be 2000 characters or fewer")
		return
	}

	customer, err := h.customers.Get(r.Context(), tenantID, customerID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "customer")
			return
		}
		slog.ErrorContext(r.Context(), "operator setup email: customer lookup", "error", err)
		respond.InternalError(w, r)
		return
	}
	email, displayName := customer.Email, customer.DisplayName
	if email == "" {
		respond.ValidationCoded(w, r, "", "missing_email",
			"this customer has no email on file — add one before sending a setup link")
		return
	}
	if displayName == "" {
		displayName = "there" // "Hi there," — fallback that reads naturally.
	}
	// Check this after the customer, so an unknown one is a 404, and before
	// the page is made.
	if !h.emailConfigured {
		respond.FromError(w, r, errs.EmailNotConfigured(), "payment_method")
		return
	}
	url, sessionID, err := h.svc.CreateSetupSession(r.Context(), tenantID, customerID, "")
	if err != nil {
		respond.FromError(w, r, err, "payment_method")
		return
	}

	if err := h.emailer.SendPaymentSetupLink(r.Context(), tenantID, email, displayName, note, url); err != nil {
		// The email only goes into a database table here, so this is a failed
		// write. A mail server that fails shows later, on the queued row.
		slog.ErrorContext(r.Context(), "operator setup email: enqueue",
			"customer_id", customerID, "to", email, "stripe_session_id", sessionID, "error", err)
		respond.Error(w, r, http.StatusBadGateway,
			"email_enqueue_failed",
			"failed to queue the setup link email — please retry; if it persists, check the email outbox dashboard")
		return
	}

	// Leave the address out. Audit rows are never changed, so it could not be
	// erased. The email queue has it.
	_ = h.auditLogger.Log(r.Context(), tenantID, "update", "customer", customerID, displayName, map[string]any{
		"action":     "setup_link_sent",
		"session_id": sessionID,
	})

	respond.JSON(w, http.StatusAccepted, SendSetupEmailResponse{
		To:      email,
		Subject: "Add a payment method",
	})
}

// operatorCreateSetupSession makes a page at Stripe for adding a card and
// returns its URL, for the operator to give to the customer. Stripe lets it be
// used once, and it expires after about a day.
func (h *Handler) operatorCreateSetupSession(w http.ResponseWriter, r *http.Request) {
	tenantID, customerID, ok := operatorIdentity(r)
	if !ok {
		respond.BadRequest(w, r, "missing tenant or customer id")
		return
	}
	var req SetupSessionRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}
	url, sessionID, err := h.svc.CreateSetupSession(r.Context(), tenantID, customerID, req.ReturnURL)
	if err != nil {
		respond.FromError(w, r, err, "payment_method")
		return
	}
	respond.JSON(w, http.StatusCreated, SetupSessionResponse{URL: url, SessionID: sessionID})
}
