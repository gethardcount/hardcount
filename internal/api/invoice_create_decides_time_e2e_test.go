package api

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A live create reads one instant: a one-off invoice with no billing window
// has its period start at its created_at.
func TestE2E_ALiveInvoiceCreateReadsOneInstant(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(ts.Close)
	tenantID := testutil.CreateTestTenant(t, db, "Live Invoice One Instant Co")
	key := createAPIKeyWithMode(t, db, tenantID, true)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}
	cust := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "live-invoice-one-instant", "display_name": "Live invoice one instant",
	}).want(t, 201, "live customer").body, "id")
	inv := call("POST", "/v1/invoices", map[string]any{
		"customer_id": cust,
		"line_items":  []map[string]any{{"description": "Setup", "quantity": 1, "unit_amount_cents": 4900}},
	}).want(t, 201, "live invoice").body
	created, err1 := time.Parse(time.RFC3339Nano, flowStr(inv, "created_at"))
	start, err2 := time.Parse(time.RFC3339Nano, flowStr(inv, "billing_period_start"))
	if err1 != nil || err2 != nil || !created.Equal(start) {
		t.Errorf("created_at %q, billing_period_start %q (%v, %v); want one instant", flowStr(inv, "created_at"), flowStr(inv, "billing_period_start"), err1, err2)
	}
}
