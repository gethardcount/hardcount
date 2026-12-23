package pricelist

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
)

// loadRegistry loads the built-in lists, and fails the test when they are
// broken.
func loadRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	return reg
}

// markup_percent is read exactly, from a number and from a string: a float64
// would read this one as 100000. Left out or null, it is not chosen.
func TestReadMarkup_Exact(t *testing.T) {
	for _, raw := range []string{`99999.999999999999`, `"99999.999999999999"`} {
		got, err := readMarkup(jsontext.Value(raw))
		if err != nil || got == nil || !got.Equal(decimal.RequireFromString("99999.999999999999")) {
			t.Errorf("%s read as %v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{``, `null`} {
		if got, err := readMarkup(jsontext.Value(raw)); got != nil || err != nil {
			t.Errorf("%q read as %v, %v, want no choice", raw, got, err)
		}
	}
}

// Each refused choice is a 422 on its own field, and an unknown list a 404,
// before anything is written: this service has no database. A currency other
// than USD, EUR and GBP says why, and the fields of the old route are
// refused.
func TestCreatePlan_RefusesAChoice(t *testing.T) {
	routes := NewHandler(NewService(nil, nil, loadRegistry(t), nil, nil)).Routes()
	for _, c := range []struct {
		name, key, body string
		status          int
		want            []string
	}{
		{"unknown list", "anthropic_style", `{"name":"A","code":"a"}`, 404, []string{"price list not found"}},
		{"rupees", "ai_models", `{"name":"A","code":"a","currency":"INR"}`, 422, []string{`"param":"currency"`, "US dollar amounts, taken unchanged", "by hand"}},
		{"no provider", "ai_models", `{"name":"A","code":"a","providers":[]}`, 422, []string{`"param":"providers"`}},
		{"unknown provider", "ai_models", `{"name":"A","code":"a","providers":["google"]}`, 422, []string{`"param":"providers"`, "it has anthropic, openai"}},
		{"markup under 0", "ai_models", `{"name":"A","code":"a","markup_percent":-1}`, 422, []string{`"param":"markup_percent"`, "must be from 0 to 1000"}},
		{"markup over 1000", "ai_models", `{"name":"A","code":"a","markup_percent":1000.01}`, 422, []string{`"param":"markup_percent"`, "must be from 0 to 1000"}},
		{"markup in words", "ai_models", `{"name":"A","code":"a","markup_percent":"thirty"}`, 422, []string{`"param":"markup_percent"`}},
		{"markup true", "ai_models", `{"name":"A","code":"a","markup_percent":true}`, 422, []string{`"param":"markup_percent"`, "must be a number"}},
		// Refused from the digits and exponent alone, before any arithmetic.
		{"markup tiny", "ai_models", `{"name":"A","code":"a","markup_percent":"1e-50000000"}`, 422, []string{`"param":"markup_percent"`, "decimal places"}},
		{"markup huge", "ai_models", `{"name":"A","code":"a","markup_percent":1e100000000}`, 422, []string{`"param":"markup_percent"`, "too large"}},
		{"the old body", "ai_models", `{"overrides":{"plan_code":"a"}}`, 422, []string{"overrides"}},
	} {
		req := httptest.NewRequest(http.MethodPost, "/"+c.key+"/plans", strings.NewReader(c.body))
		req = req.WithContext(requesttest.Context(req.Context()))
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
		}
		for _, w := range c.want {
			if !strings.Contains(rec.Body.String(), w) {
				t.Errorf("%s: %s, want %s in it", c.name, rec.Body, w)
			}
		}
	}
}

// TestApplyUpdate_EffectiveNowIs400: applying an update may ask for
// next_period or from_now, as a price write may; now is refused with 400
// before the plan is read.
func TestApplyUpdate_EffectiveNowIs400(t *testing.T) {
	routes := NewHandler(NewService(nil, nil, loadRegistry(t), nil, nil)).PlanRoutes()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"fingerprint":"f","effective":"now"}`))
	req = req.WithContext(requesttest.Context(req.Context()))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if body := rec.Body.String(); rec.Code != http.StatusBadRequest || !strings.Contains(body, "from_now") {
		t.Errorf("effective now: %d %s, want 400 naming from_now", rec.Code, body)
	}
}
