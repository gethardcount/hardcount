package tenantstripe

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// AuditLogger writes audit rows. *audit.Logger implements it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

// Handler serves the tenant's Stripe connection. Mount it at
// /v1/settings/stripe, behind the middleware that puts the tenant on ctx. The
// mode in the body or the path names the connection. The service refuses any
// mode but the caller's own (checkMode).
type Handler struct {
	svc         *Service
	auditLogger AuditLogger
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger sets what records each connect, delete and new webhook
// secret.
func (h *Handler) SetAuditLogger(a AuditLogger) {
	h.auditLogger = a
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.connect)
	r.Get("/", h.list)
	r.Delete("/{mode}", h.delete)
	r.Patch("/{mode}/webhook", h.setWebhook)
	return r
}

func (h *Handler) connect(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		respond.Unauthorized(w, r, "missing tenant context")
		return
	}

	var in ConnectInput
	if !respond.DecodeStrict(w, r, &in) {
		return
	}

	creds, err := h.svc.Connect(r.Context(), tenantID, in)
	if err != nil {
		respond.FromError(w, r, err, "stripe_credentials")
		return
	}
	// Record that a connection was made, never the secret key.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCreate, "stripe_credentials", creds.ID, "", map[string]any{
		"action":   "connected",
		"livemode": creds.Livemode,
	})
	respond.JSON(w, http.StatusOK, creds)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		respond.Unauthorized(w, r, "missing tenant context")
		return
	}

	creds, err := h.svc.List(r.Context(), tenantID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list stripe credentials", "error", err)
		return
	}
	if creds == nil {
		creds = []domain.StripeProviderCredentials{}
	}
	respond.JSON(w, http.StatusOK, map[string]any{"data": creds})
}

// SetWebhookInput is the body of PATCH /v1/settings/stripe/{mode}/webhook.
type SetWebhookInput struct {
	WebhookSecret string `json:"webhook_secret"`
}

func (h *Handler) setWebhook(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		respond.Unauthorized(w, r, "missing tenant context")
		return
	}

	mode := chi.URLParam(r, "mode")
	livemode, ok := parseMode(mode)
	if !ok {
		respond.BadRequest(w, r, `mode must be "test" or "live"`)
		return
	}

	var in SetWebhookInput
	if !respond.DecodeStrict(w, r, &in) {
		return
	}

	creds, err := h.svc.SetWebhookSecret(r.Context(), tenantID, livemode, in.WebhookSecret)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "stripe_credentials")
			return
		}
		respond.FromError(w, r, err, "stripe_credentials")
		return
	}
	// Record that the secret changed, never the secret.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRotate, "stripe_credentials", creds.ID, "", map[string]any{
		"action":   "webhook_secret_set",
		"livemode": livemode,
	})
	respond.JSON(w, http.StatusOK, creds)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		respond.Unauthorized(w, r, "missing tenant context")
		return
	}

	mode := chi.URLParam(r, "mode")
	livemode, ok := parseMode(mode)
	if !ok {
		respond.BadRequest(w, r, `mode must be "test" or "live"`)
		return
	}

	if err := h.svc.Delete(r.Context(), tenantID, livemode); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "stripe_credentials")
			return
		}
		if errors.Is(err, errs.ErrForbidden) {
			respond.FromError(w, r, err, "stripe_credentials")
			return
		}
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "delete stripe credentials", "error", err)
		return
	}
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionDelete, "stripe_credentials", "", "", map[string]any{
		"livemode": livemode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func parseMode(mode string) (bool, bool) {
	switch mode {
	case "live":
		return true, true
	case "test":
		return false, true
	default:
		return false, false
	}
}
