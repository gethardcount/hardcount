package recipe

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
)

// TestRecipePreview_ReadsAMarkupExactly sends markup_percent as a JSON number
// and as a string: both give the same prices, at list × 1.125. A number with
// more digits than a float64 holds is refused with the digits as sent; as a
// float64 it would read 100000.
func TestRecipePreview_ReadsAMarkupExactly(t *testing.T) {
	routes := NewHandler(NewService(nil, newMemStore(), loadRegistry(t), nil, nil)).Routes()
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/ai_models/preview", strings.NewReader(body))
		req = req.WithContext(requesttest.Context(req.Context()))
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	number, text := post(`{"overrides":{"markup_percent":12.5}}`), post(`{"overrides":{"markup_percent":"12.5"}}`)
	if number.Code != http.StatusOK || number.Body.String() != text.Body.String() {
		t.Fatalf("number: %d %s\nstring: %d %s", number.Code, number.Body, text.Code, text.Body)
	}
	var res PreviewResult
	if err := json.Unmarshal(number.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range res.Objects.Plans[0].Prices {
		if p.DimensionMatch["model"] == "claude-opus-4.5" && p.DimensionMatch["token_type"] == "input" {
			found = true
			if want := decimal.RequireFromString("0.0005625"); !p.UnitAmountCents.Equal(want) {
				t.Errorf("claude-opus-4.5 input: %s, want 0.0005 × 1.125 = %s", p.UnitAmountCents, want)
			}
		}
	}
	if !found {
		t.Error("no claude-opus-4.5 input price in the preview")
	}

	long := post(`{"overrides":{"markup_percent":99999.999999999999}}`)
	if long.Code != http.StatusUnprocessableEntity || !strings.Contains(long.Body.String(), "got 99999.999999999999") {
		t.Errorf("long markup: %d %s, want 422 naming 99999.999999999999", long.Code, long.Body)
	}
}

// TestApplyUpdate_EffectiveNowIs400: applying an update may ask for
// next_period or from_now, as a price write may; now is refused with 400
// before the plan is read.
func TestApplyUpdate_EffectiveNowIs400(t *testing.T) {
	routes := NewHandler(NewService(nil, newMemStore(), loadRegistry(t), nil, nil)).PlanRoutes()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"fingerprint":"f","effective":"now"}`))
	req = req.WithContext(requesttest.Context(req.Context()))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if body := rec.Body.String(); rec.Code != http.StatusBadRequest || !strings.Contains(body, "from_now") {
		t.Errorf("effective now: %d %s, want 400 naming from_now", rec.Code, body)
	}
}
