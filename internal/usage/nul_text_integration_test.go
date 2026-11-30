package usage_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestIngest_NULInATextFieldIsAVerdict: an event field holding a NUL
// character (valid JSON, "\u0000") is refused with 422 on that field at the
// single and batch doors, and nothing is written. A Postgres text or jsonb
// value cannot hold the character, so the write, or the customer or meter
// lookup, would fail on every retry, and a 5xx would have the client send
// the event forever.
func TestIngest_NULInATextFieldIsAVerdict(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Ingest NUL Text")
	insertTestCustomer(t, db, tenantID, "cus_nul")
	insertTestMeter(t, db, tenantID, "mtr_nul", "api_call_nul")
	h := usage.NewHandler(
		usage.NewService(usage.NewPostgresStore(db)),
		customer.NewPostgresStore(db),
		pricing.NewService(pricing.NewPostgresStore(db)),
	)
	ctx := auth.WithTenantID(postgres.WithLivemode(context.Background(), false), tenantID)

	for _, c := range []struct{ name, field, event string }{
		{"idempotency_key", "idempotency_key", `{"external_customer_id":"cus_nul","event_name":"api_call_nul","quantity":1,"idempotency_key":"nul-k\u0000"}`},
		{"external_customer_id", "external_customer_id", `{"external_customer_id":"cus\u0000nul","event_name":"api_call_nul","quantity":1,"idempotency_key":"nul-c"}`},
		{"event_name", "event_name", `{"external_customer_id":"cus_nul","event_name":"api\u0000call","quantity":1,"idempotency_key":"nul-e"}`},
		{"a dimension's value", "dimensions", `{"external_customer_id":"cus_nul","event_name":"api_call_nul","quantity":1,"idempotency_key":"nul-dv","dimensions":{"model":"a\u0000b"}}`},
		{"a dimension's key", "dimensions", `{"external_customer_id":"cus_nul","event_name":"api_call_nul","quantity":1,"idempotency_key":"nul-dk","dimensions":{"mo\u0000del":"a"}}`},
	} {
		for _, door := range []string{"single", "batch"} {
			t.Run(c.name+"/"+door, func(t *testing.T) {
				path, body, named := "/", c.event, `"param":"`+c.field+`"`
				if door == "batch" {
					path, body, named = "/batch", "["+c.event+"]", `event[0]: `+c.field
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
				rec := httptest.NewRecorder()
				h.Routes().ServeHTTP(rec, req)
				if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), named) {
					t.Errorf("%d %s, want 422 naming %s", rec.Code, rec.Body.String(), c.field)
				}
				if n := storedEvents(t, db, tenantID); n != 0 {
					t.Errorf("%d events stored, want 0", n)
				}
			})
		}
	}
}

// storedEvents counts the tenant's usage events, outside row-level security.
func storedEvents(t *testing.T, db *postgres.DB, tenantID string) int {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM usage_events WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
