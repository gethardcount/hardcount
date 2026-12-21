package creditnote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
)

// TestRefundUnusedCredit_UnknownFieldsRefused: the refund of a top-up's
// unused credit has one body, with one place for its split. A field of the
// credit note create, or the commit_relief block it once took, gets the
// unknown-field 422 naming it, and so does invoice_id, which the path gives.
// The service never runs (the handler has none here).
func TestRefundUnusedCredit_UnknownFieldsRefused(t *testing.T) {
	srv := chi.NewRouter()
	srv.Post("/{id}", NewHandler(nil, HandlerDeps{}).RefundUnusedCredit)
	for _, c := range []struct{ field, value string }{
		{"commit_relief", `{"retire_all":true}`},
		{"lines", `[{"description":"Refund","quantity":1,"unit_amount_cents":100}]`},
		{"stripe_refund_id", `"re_1"`},
		{"invoice_id", `"inv_1"`},
	} {
		t.Run(c.field, func(t *testing.T) {
			body := `{"retire_all":true,"out_of_band_amount_cents":5000,"` + c.field + `":` + c.value + `}`
			req := httptest.NewRequest(http.MethodPost, "/inv_1", strings.NewReader(body))
			req = req.WithContext(auth.WithTenantID(req.Context(), "t1"))
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422; body %s", rr.Code, rr.Body.String())
			}
			var env struct {
				Error struct {
					Param string `json:"param"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &env)
			if env.Error.Param != c.field {
				t.Errorf("param: got %q, want %q; body %s", env.Error.Param, c.field, rr.Body.String())
			}
		})
	}
}
