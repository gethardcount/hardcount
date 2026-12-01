package gate

import (
	"net/http"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
)

// Handler serves GET /v1/gate.
type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// Get answers 200 with a decision for every customer, an unknown one and an
// empty ID included: an error means only that there is no answer. The ID is a
// query parameter because it may hold a slash.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.Ask(r.Context(), auth.TenantID(r.Context()), r.URL.Query().Get("external_customer_id"))
	if err != nil {
		respond.FromError(w, r, err, "gate")
		return
	}
	respond.JSON(w, r, http.StatusOK, d)
}
