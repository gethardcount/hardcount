package api

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// A credit note the cancel route issues is dated at the cancel's instant: one
// read of the server's clock, the one the server is built with (here a fixed
// past instant, not the machine's).
func TestE2E_SubscriptionCreditNotesAreOnTheServersClock(t *testing.T) {
	serverAt := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	r := newDatesRigOn(t, "Sub credit note real time Co", clock.NewFake(serverAt))
	sub, _ := r.subWithItem("cn-real-cancel", r.planID)
	r.call("POST", "/v1/invoices/"+flowStr(r.dayOne(sub), "id")+"/record-payment", flowReq{body: map[string]any{"note": "Wire"}}).want(t, 200, "pay day-1 offline")
	cust := flowStr(r.call("GET", "/v1/subscriptions/"+sub, flowReq{}).want(t, 200, "read subscription").body, "customer_id")

	r.call("POST", "/v1/subscriptions/"+sub+"/cancel", flowReq{}).want(t, 200, "cancel now")

	notes := flowList(r.call("GET", "/v1/credit-notes?customer_id="+cust+"&limit=100", flowReq{}).want(t, 200, "list credit notes").body, "data")
	if len(notes) == 0 {
		t.Fatal("the cancel issued no credit note")
	}
	for _, n := range notes {
		if got := at(t, n, "issued_at"); !got.Equal(serverAt) {
			t.Errorf("credit note %s issued_at %s; want the server's %s", n["id"], got, serverAt)
		}
	}
}
