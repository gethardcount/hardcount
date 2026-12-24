package creditnote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// refundUnusedCredit posts body to the refund of a top-up's unused credit,
// served by a handler with no service, so only a refusal made before the
// service runs can answer.
func refundUnusedCredit(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	srv := chi.NewRouter()
	srv.Post("/{id}", testparts.Fill(NewHandler(nil, HandlerDeps{})).RefundUnusedCredit)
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

// The refund takes the credit asked for, or all the unused credit, and refunds
// what that credit cost, never more than is left. A part that returns all of room
// is refused, with the figures of all_unused_credit.
func TestCreditToRevoke(t *testing.T) {
	// Paid 110.00 for 100.00 of credit. No amount of it costs exactly 40.09
	// (36.44 costs 40.08 and 36.45 costs 40.10).
	paidAboveFace := paidTopup{TopupGrant: domain.TopupGrant{GrantedCents: 10000}, grossPaid: 11000, unused: 10000}
	paidBelowFace := paidTopup{TopupGrant: domain.TopupGrant{GrantedCents: 10000}, grossPaid: 9000, unused: 10000}
	for _, tc := range []struct {
		name         string
		topup        paidTopup
		leftToReturn int64
		ask          int64 // credit_cents; 0 asks for all_unused_credit
		credit, cash int64
		refusal      string // in the refusal's message; "" when it goes ahead
	}{
		{"all, worth more than is left", paidAboveFace, 4009, 0, 10000, 4009, ""},
		{"credit_cents of all the unused credit, worth more than is left", paidAboveFace, 4009, 10000, 10000, 4009, ""},
		{"a part worth more than is left", paidAboveFace, 4009, 5000, 10000, 4009, "returns the last of the payment, so it takes all $100.00 of unused credit; send all_unused_credit"},
		{"all, at a discount, worth more than is left", paidBelowFace, 4000, 0, 10000, 4000, ""},
		{"all, worth less than is left", paidBelowFace, 9500, 0, 10000, 9000, ""},
		{"a part, at a discount", paidBelowFace, 9000, 3000, 3000, 2700, ""},
		{"a part worth less than a cent", paidTopup{TopupGrant: domain.TopupGrant{GrantedCents: 10000}, grossPaid: 1000, unused: 10000}, 1000, 1, 0, 0, "refunds less than one cent"},
		{"more than is unused", paidBelowFace, 4000, 10001, 0, 0, "Only $100.00 of the $100.01 of credit asked for is unused (usage not invoiced yet counts as used), refundable for $40.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credit, cash, err := creditToRevoke(UnusedCreditRefundInput{CreditCents: tc.ask, AllUnusedCredit: tc.ask == 0}, tc.topup, tc.leftToReturn, "USD")
			if credit != tc.credit || cash != tc.cash {
				t.Errorf("credit %d for cash %d, want %d for %d", credit, cash, tc.credit, tc.cash)
			}
			if tc.refusal == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if tc.refusal != "" && (errs.Field(err) != "credit_cents" || !strings.Contains(err.Error(), tc.refusal)) {
				t.Errorf("err = %v, want refused on credit_cents with %q", err, tc.refusal)
			}
		})
	}
}
