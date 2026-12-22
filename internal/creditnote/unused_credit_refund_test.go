package creditnote

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// refundUnusedCredit posts body to the refund of a top-up's unused credit,
// served by a handler with no service, so only a refusal made before the
// service runs can answer.
func refundUnusedCredit(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	srv := chi.NewRouter()
	srv.Post("/{id}", NewHandler(nil, HandlerDeps{}).RefundUnusedCredit)
	req := httptest.NewRequest(http.MethodPost, "/inv_1", strings.NewReader(body))
	req = req.WithContext(auth.WithTenantID(req.Context(), "t1"))
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

// errorParam is the param of a 422's error.
func errorParam(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422; body %s", rr.Code, rr.Body.String())
	}
	var env struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &env)
	return env.Error.Param
}

// TestRefundUnusedCredit_UnknownFieldsRefused: the refund of a top-up's
// unused credit has one body. A field of the credit note create, the
// commit_relief block it once took, that block's retire_all, or the amounts
// that split the cash, gets the unknown-field 422 naming it, and so does
// invoice_id, which the path gives.
func TestRefundUnusedCredit_UnknownFieldsRefused(t *testing.T) {
	for _, c := range []struct{ field, value string }{
		{"commit_relief", `{"retire_all":true}`},
		{"retire_all", `true`},
		{"lines", `[{"description":"Refund","quantity":1,"unit_amount_cents":100}]`},
		{"stripe_refund_id", `"re_1"`},
		{"invoice_id", `"inv_1"`},
		{"refund_amount_cents", `0`},
		{"out_of_band_amount_cents", `5000`},
	} {
		t.Run(c.field, func(t *testing.T) {
			rr := refundUnusedCredit(t, `{"all_unused_credit":true,"paid_out_of_band":true,"`+c.field+`":`+c.value+`}`)
			if got := errorParam(t, rr); got != c.field {
				t.Errorf("param: got %q, want %q; body %s", got, c.field, rr.Body.String())
			}
		})
	}
}

// TestRefundUnusedCredit_AmountAndAllRefused: credit_cents with
// all_unused_credit can be read two ways, so it gets a 422 saying to send
// one. The commit_relief block took all of it and ignored the amount.
func TestRefundUnusedCredit_AmountAndAllRefused(t *testing.T) {
	rr := refundUnusedCredit(t, `{"credit_cents":3000,"all_unused_credit":true}`)
	if got := errorParam(t, rr); got != "credit_cents" || !strings.Contains(rr.Body.String(), "not both") {
		t.Errorf("param %q, body %s; want a 422 on credit_cents saying not both", got, rr.Body.String())
	}
}

// TestCardTakes: an unused credit refund to the card needs a card that can
// take all of its cash. After a lost dispute the refusal names
// paid_out_of_band. A card with less left than the credit notes leave means
// wrong records, so it is an internal error, never a refusal the operator
// could act on.
func TestCardTakes(t *testing.T) {
	inv := domain.Invoice{ID: "hc_inv_1", Currency: "USD", StripePaymentIntentID: "pi_1"}
	if err := cardTakes(5400, cardRoom{refundable: 5400}, inv); err != nil {
		t.Errorf("the card has just enough: %v, want nil", err)
	}
	if err := cardTakes(5400, cardRoom{refundable: 9000, lost: true}, inv); errs.Field(err) != "paid_out_of_band" || !strings.Contains(err.Error(), "$54.00") {
		t.Errorf("after a lost dispute: %v, want a 422 on paid_out_of_band naming the $54.00", err)
	}
	if err := cardTakes(5400, cardRoom{refundable: 5399}, inv); err == nil || errors.Is(err, errs.ErrValidation) || errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("less left on the card: %v, want an internal error", err)
	}
}
