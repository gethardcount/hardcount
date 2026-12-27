package dashmembers

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
)

// Handler serves the member list and the removal, mounted at /v1/members
// behind the auth chain.
type Handler struct {
	svc *Service
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Delete("/{userID}", h.removeMember)
	return r
}

// MemberView mirrors web-v2/src/lib/members.ts MemberView.
type MemberView struct {
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	JoinedAt string `json:"joined_at"`
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	members, err := h.svc.List(ctx, auth.TenantID(ctx))
	if err != nil {
		respond.FromError(w, r, err, "members")
		return
	}
	mv := make([]MemberView, 0, len(members))
	for _, m := range members {
		mv = append(mv, MemberView{
			UserID: m.UserID, Email: m.Email, Role: m.Role,
			JoinedAt: m.JoinedAt.Format(time.RFC3339),
		})
	}
	respond.JSON(w, r, http.StatusOK, map[string]any{"members": mv})
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	ctx := r.Context()
	c := auth.CallerOf(ctx)
	targetUserID := chi.URLParam(r, "userID")
	if err := h.svc.RemoveMember(ctx, c.TenantID, c.UserID, targetUserID); err != nil {
		respond.FromError(w, r, err, "member")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
