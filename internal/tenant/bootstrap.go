// Package tenant creates an account with its first user and keys, and stores
// each account's settings.
package tenant

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// BootstrapHandler serves POST /v1/bootstrap, which creates the first account
// with RunBootstrap. It needs the token in HARDCOUNT_BOOTSTRAP_TOKEN, and
// answers 409 once any tenant exists.
type BootstrapHandler struct {
	db    *postgres.DB
	deps  BootstrapDeps
	token string // Required token from HARDCOUNT_BOOTSTRAP_TOKEN env var; empty = disabled
}

func NewBootstrapHandler(db *postgres.DB, deps BootstrapDeps) *BootstrapHandler {
	return &BootstrapHandler{
		db:    db,
		deps:  deps,
		token: strings.TrimSpace(os.Getenv("HARDCOUNT_BOOTSTRAP_TOKEN")),
	}
}

func (h *BootstrapHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.bootstrap)
	return r
}

// BootstrapRequest is the body of POST /v1/bootstrap. The token is here or in
// the Authorization header, never in the query, which proxies write to their
// logs. RunBootstrap has the defaults of the owner's fields.
type BootstrapRequest struct {
	TenantName    string `json:"tenant_name"`
	Token         string `json:"token"`
	OwnerEmail    string `json:"owner_email"`
	OwnerPassword string `json:"owner_password"`
}

// BootstrapResponse is POST /v1/bootstrap's 201.
type BootstrapResponse struct {
	Tenant            domain.Tenant `json:"tenant"`
	OwnerEmail        string        `json:"owner_email"`
	OwnerPassword     string        `json:"owner_password"`
	PasswordGenerated bool          `json:"password_generated"`
	SecretKeyTest     string        `json:"secret_key_test"`
	SecretKeyLive     string        `json:"secret_key_live"`
	Message           string        `json:"message"`
}

func (h *BootstrapHandler) bootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Read the body first. It may be empty, because the token can be in the
	// header. An error about the body says nothing about the token.
	var req BootstrapRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}

	// Check for a tenant before looking at the token (ADR-073). On a server
	// that is already set up, every caller then gets the same 409, so the
	// answer never says whether a token is right or even set. A caller without
	// the token can learn whether the server is set up, which is accepted.
	//
	// RunBootstrap checks again under its lock. That check decides.
	var bootstrapped bool
	if err := h.db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenants)`).Scan(&bootstrapped); err != nil {
		respond.InternalError(w, r)
		return
	}
	if bootstrapped {
		respond.Error(w, r, http.StatusConflict, "already_bootstrapped",
			"bootstrap already completed — tenants exist")
		return
	}

	if h.token == "" {
		respond.Error(w, r, http.StatusForbidden, "forbidden",
			"bootstrap disabled — set HARDCOUNT_BOOTSTRAP_TOKEN env var to enable")
		return
	}

	provided := strings.TrimSpace(req.Token)
	if provided == "" {
		provided = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	// Compare in constant time, so the time an answer takes does not help
	// anyone guess the token.
	if subtle.ConstantTimeCompare([]byte(provided), []byte(h.token)) != 1 {
		respond.Error(w, r, http.StatusForbidden, "forbidden",
			"invalid bootstrap token")
		return
	}

	result, err := RunBootstrap(ctx, h.db, h.deps, BootstrapOpts{
		TenantName:      req.TenantName,
		OwnerEmail:      req.OwnerEmail,
		OwnerPassword:   req.OwnerPassword,
		FirstTenantOnly: true,
	})
	if err != nil {
		if errors.Is(err, ErrAlreadyBootstrapped) {
			// Another request created the first tenant after the check above.
			respond.Error(w, r, http.StatusConflict, "already_bootstrapped",
				"bootstrap already completed — tenants exist")
			return
		}
		// Nothing was written: a refused field is a 422, and an email that is
		// taken is a 409.
		respond.FromError(w, r, err, "bootstrap")
		return
	}

	respond.JSON(w, http.StatusCreated, BootstrapResponse{
		Tenant:            result.Tenant,
		OwnerEmail:        result.OwnerUser.Email,
		OwnerPassword:     result.OwnerPassword,
		PasswordGenerated: result.PasswordGenerated,
		SecretKeyTest:     result.TestSecretKey,
		SecretKeyLive:     result.LiveSecretKey,
		Message:           "Bootstrap complete. Save these credentials — they will not be shown again.",
	})
}
