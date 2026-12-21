package invoice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// TestUnusedCredit_AsksForWhatTheQuerySays: the preview previews all the
// unused credit unless credit_cents asks for part of it, and refuses a
// credit_cents that is not a whole number from 1.
func TestUnusedCredit_AsksForWhatTheQuerySays(t *testing.T) {
	spy := &spyTopupCredit{}
	svc := NewService(newMemStore(), nil, newMemNumberer())
	svc.SetTopupCreditReader(spy)
	h := &Handler{svc: svc}
	get := func(query string) int {
		req := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", "hc_inv_1")
		ctx := context.WithValue(auth.WithTenantID(req.Context(), "t1"), chi.RouteCtxKey, rctx)
		rr := httptest.NewRecorder()
		h.unusedCredit(rr, req.WithContext(ctx))
		return rr.Code
	}
	for _, q := range []string{"", "credit_cents=3000"} {
		if code := get(q); code != http.StatusOK {
			t.Errorf("GET ?%s: %d, want 200", q, code)
		}
	}
	for _, q := range []string{"credit_cents=0", "credit_cents=-5", "credit_cents=12.5"} {
		if code := get(q); code != http.StatusUnprocessableEntity {
			t.Errorf("GET ?%s: %d, want 422", q, code)
		}
	}
	want := []domain.UnusedCreditRefundAsk{{AllUnusedCredit: true}, {CreditCents: 3000}}
	if len(spy.asks) != 2 || spy.asks[0] != want[0] || spy.asks[1] != want[1] {
		t.Errorf("asks %+v, want %+v", spy.asks, want)
	}
}
