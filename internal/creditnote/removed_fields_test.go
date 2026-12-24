package creditnote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestCreate_RemovedFieldsAreUnknown: a create that sends a field the request
// no longer has, with any value, gets the unknown-field 422 naming it, before
// the service runs (the handler has none here).
func TestCreate_RemovedFieldsAreUnknown(t *testing.T) {
	srv := testparts.Fill(NewHandler(nil, HandlerDeps{})).Routes()
	for _, c := range []struct{ field, value string }{
		{"lines", `[]`},
		{"refund_amount_cents", `100`},
		{"out_of_band_amount_cents", `0`},
		{"auto_issue", `true`},
		{"auto_issue", `false`},
		{"refund_type", `"refund"`},
		{"credit_amount_cents", `0`},
		{"commit_relief", `{"retire_all":true}`},
	} {
		t.Run(c.field+"="+c.value, func(t *testing.T) {
			body := `{"invoice_id":"inv_1","reason":"Refund made in Stripe","stripe_refund_id":"re_1","` + c.field + `":` + c.value + `}`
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
