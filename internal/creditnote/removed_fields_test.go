package creditnote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
)

// TestCreate_RemovedFieldsAreUnknown: auto_issue, refund_type,
// credit_amount_cents and commit_relief are no longer request fields, so a
// create that sends one, with any value, gets the unknown-field 422 naming
// it, before the service runs (the handler has none here). A top-up's unused
// credit is refunded at POST /v1/invoices/{id}/unused-credit/refund.
func TestCreate_RemovedFieldsAreUnknown(t *testing.T) {
	srv := NewHandler(nil, HandlerDeps{}).Routes()
	for _, c := range []struct{ field, value string }{
		{"auto_issue", `true`},
		{"auto_issue", `false`},
		{"refund_type", `"refund"`},
		{"credit_amount_cents", `0`},
		{"commit_relief", `{"retire_all":true}`},
	} {
		t.Run(c.field+"="+c.value, func(t *testing.T) {
			body := `{"invoice_id":"inv_1","reason":"Refund made in Stripe","stripe_refund_id":"re_1","refund_amount_cents":100,"lines":[{"description":"Refund","quantity":1,"unit_amount_cents":100}],"` + c.field + `":` + c.value + `}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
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
