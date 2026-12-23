package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A price bills one rate per unit, unit_amount_cents (ADR-130 §3, as amended
// 2026-12-07). The routes that write a price's content, POST /v1/plans and
// POST and PATCH /v1/plans/{plan_id}/prices, refuse a price with no rate or
// with a key they do not know, so a client is told rather than billed
// differently. A price is answered with its rate and none of the removed
// fields.

// shapeDoor posts one price body to a route, on a fresh store, and answers
// with the status it wants for a good body. prefix starts the param of a
// failed check on a price's field.
type shapeDoor struct {
	name   string
	ok     int
	prefix string
	send   func(t *testing.T, price string) *httptest.ResponseRecorder
}

var shapeDoors = []shapeDoor{
	{
		name:   "create",
		ok:     http.StatusCreated,
		prefix: "prices[0].",
		send: func(t *testing.T, price string) *httptest.ResponseRecorder {
			store := newMemStore()
			meter, _ := store.CreateMeter(context.Background(), "tnt_test", domain.Meter{EventName: "calls", Name: "Calls"}, nil)
			h := NewHandler(NewService(store))
			return doJSON(t, h.createPlan, http.MethodPost, "/", `{"code":"p","name":"P","currency":"USD","prices":[{"meter_id":"`+meter.ID+`"`+lead(price)+`}]}`, nil)
		},
	},
	{
		name: "add",
		ok:   http.StatusCreated,
		send: func(t *testing.T, price string) *httptest.ResponseRecorder {
			store := newMemStore()
			plan, seeded := seedPlanWithPrice(store, "tnt_test")
			h := NewHandler(NewService(store))
			return doJSON(t, h.addPrice, http.MethodPost, "/", `{"meter_id":"`+seeded.MeterID+`","dimension_match":{"model":"a"}`+lead(price)+`}`, map[string]string{"id": plan.ID})
		},
	},
	{
		name: "edit",
		ok:   http.StatusOK,
		send: func(t *testing.T, price string) *httptest.ResponseRecorder {
			store := newMemStore()
			plan, seeded := seedPlanWithPrice(store, "tnt_test")
			h := NewHandler(NewService(store))
			return doJSON(t, h.editPrice, http.MethodPatch, "/", `{`+price+`}`, map[string]string{"id": plan.ID, "price_id": seeded.ID})
		},
	},
}

// lead puts a comma before a body fragment that is not empty.
func lead(price string) string {
	if price == "" {
		return ""
	}
	return "," + price
}

// TestPriceShape_RateTakenAndBodyChecked: each door takes a decimal rate and
// answers it without the price fields that were removed. A price with no rate
// is a 422 naming the field with the door's prefix. An unknown key, here a
// misspelt rate, is a 422 naming the bare key, also inside plan create's
// prices.
func TestPriceShape_RateTakenAndBodyChecked(t *testing.T) {
	for _, door := range shapeDoors {
		rr := door.send(t, `"unit_amount_cents":"0.0035"`)
		if rr.Code != door.ok {
			t.Fatalf("%s: status %d, want %d; body %s", door.name, rr.Code, door.ok, rr.Body.String())
		}
		if body := rr.Body.String(); !strings.Contains(body, `"unit_amount_cents":"0.0035"`) {
			t.Errorf("%s: answered %s, want unit_amount_cents 0.0035", door.name, body)
		}
		for _, gone := range []string{`"mode"`, `"tiers"`, `"package_size"`, `"package_amount_cents"`} {
			if strings.Contains(rr.Body.String(), gone) {
				t.Errorf("%s: the answer holds %s: %s", door.name, gone, rr.Body.String())
			}
		}

		for _, tc := range []struct{ price, param string }{
			{``, door.prefix + "unit_amount_cents"},
			{`"unit_amount_cent":"1"`, "unit_amount_cent"},
		} {
			rr := door.send(t, tc.price)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s %s: status %d, want 422; body %s", door.name, tc.price, rr.Code, rr.Body.String())
				continue
			}
			if param, _ := errorParam(t, rr); param != tc.param {
				t.Errorf("%s %s: 422 names %q, want %q", door.name, tc.price, param, tc.param)
			}
		}
	}
}
