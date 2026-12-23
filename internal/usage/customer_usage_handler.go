package usage

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/api/timefilter"
	"github.com/gethardcount/hardcount/internal/auth"
)

// CustomerUsageHandler serves GET /v1/customers/{id}/usage.
type CustomerUsageHandler struct {
	svc *CustomerUsageService
}

// NewCustomerUsageHandler returns a handler on svc.
func NewCustomerUsageHandler(svc *CustomerUsageService) *CustomerUsageHandler {
	return &CustomerUsageHandler{svc: svc}
}

// CustomerUsageRoutes returns the routes under /v1/customers/{id}/usage. Its
// handler reads the customer from the "id" of that path.
func (h *CustomerUsageHandler) CustomerUsageRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.get)
	return r
}

func (h *CustomerUsageHandler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "id")
	if customerID == "" {
		respond.BadRequest(w, r, "customer id is required")
		return
	}

	period, err := parseUsagePeriodQuery(r)
	if err != nil {
		respond.FromError(w, r, err, "customer_usage")
		return
	}

	result, err := h.svc.Get(r.Context(), tenantID, customerID, period)
	if err != nil {
		respond.FromError(w, r, err, "customer")
		return
	}

	respond.JSON(w, r, http.StatusOK, result)
}

// parseUsagePeriodQuery reads ?from= and ?to=, each an RFC 3339 time or a
// YYYY-MM-DD date. With neither, the period is empty and the service takes
// the current one.
func parseUsagePeriodQuery(r *http.Request) (CustomerUsagePeriod, error) {
	from, to, err := timefilter.ParseRange(r, "from", "to")
	if err != nil {
		return CustomerUsagePeriod{}, err
	}
	return CustomerUsagePeriod{From: from, To: to}, nil
}
