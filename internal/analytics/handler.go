// Package analytics computes the numbers on the dashboard's overview, such as
// revenue and what customers owe.
package analytics

import (
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Handler serves the numbers on the dashboard's overview.
type Handler struct {
	db *postgres.DB
}

func NewHandler(db *postgres.DB) *Handler {
	return &Handler{db: db}
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/overview", h.overview)
	return r
}

// Period is the time the numbers are for, and the time of the same length
// before it, to compare with. The end is not included.
type Period struct {
	Key       string
	Start     time.Time
	End       time.Time
	PrevStart time.Time
	PrevEnd   time.Time
}

// parsePeriod returns the Period for the query parameter. An unknown value
// means 30 days.
func parsePeriod(key string) Period {
	now := time.Now().UTC()
	var days int
	switch key {
	case "7d":
		days = 7
	case "90d":
		days = 90
	case "12m":
		days = 365
	case "30d":
		days = 30
	default:
		key = "30d"
		days = 30
	}
	start := now.AddDate(0, 0, -days)
	return Period{
		Key:       key,
		Start:     start,
		End:       now,
		PrevStart: start.AddDate(0, 0, -days),
		PrevEnd:   start,
	}
}
