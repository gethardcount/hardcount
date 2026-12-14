package creditnote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
)

// TestCreate_AutoIssueFalseRefused: auto_issue is no longer an API field, but
// a create that sends false asks for a draft, which no credit note can be. The
// handler refuses it with a 422 naming the field on both create shapes,
// before the service runs (the handler has none here).
func TestCreate_AutoIssueFalseRefused(t *testing.T) {
	srv := NewHandler(nil, HandlerDeps{}).Routes()
	for name, body := range map[string]string{
		"commit relief":         `{"invoice_id":"inv_1","reason":"Unused credit","commit_relief":{"retire_all":true},"auto_issue":false}`,
		"refund made in Stripe": `{"invoice_id":"inv_1","reason":"Refund made in Stripe","stripe_refund_id":"re_1","refund_amount_cents":100,"lines":[{"description":"Refund","quantity":1,"unit_amount_cents":100}],"auto_issue":false}`,
	} {
		t.Run(name, func(t *testing.T) {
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
			if env.Error.Param != "auto_issue" {
				t.Errorf("param: got %q, want auto_issue", env.Error.Param)
			}
		})
	}
}
