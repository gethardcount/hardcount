package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_IdempotencyKey_HandlerPanic_RetryGetsThe500AtOnce: a request sent
// with an Idempotency-Key whose handler panics after its change committed
// answers 500 internal_error, and that answer is stored. A retry with the
// key gets the 500 replayed at once, and runs nothing. Before, the key stayed
// pending, because the Recoverer sits outside Idempotency: every retry got
// 409 conflict_idempotency until the orphan age, then
// conflict_idempotency_unresolved.
//
// The test makes a customer update panic at its audit row, which it writes
// after the update commits. The panic comes from an Exec, which database/sql
// unwinds cleanly; a panic inside a query that returns rows leaves the
// transaction's lock held, and the test would hang.
func TestE2E_IdempotencyKey_HandlerPanic_RetryGetsThe500AtOnce(t *testing.T) {
	testutil.SetupTestDB(t)
	crash := &panicAtAuditRow{}
	db := testutil.OpenTracedDB(t, crash)
	t.Setenv("HARDCOUNT_BOOTSTRAP_TOKEN", "idem-panic-bootstrap")
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	const email, password = "owner@idem-panic.test", "idem-panic-pw-12"
	flowBootstrap(t, ts, "idem-panic-bootstrap", email, password)
	owner := login(t, ts, email, password)
	cust := flowDo(t, ts, "POST", "/v1/customers", flowReq{cookie: owner, body: map[string]any{"external_id": "idem-panic-1", "display_name": "Acme"}}).
		want(t, 201, "create a customer")
	created := flowDo(t, ts, "POST", "/v1/api-keys", flowReq{cookie: owner, body: map[string]any{"name": "panic key", "key_type": "secret"}}).
		want(t, 201, "create a secret key")
	secret := flowStr(created.body, "raw_key")

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/customers/"+flowStr(cust.body, "id"),
			strings.NewReader(`{"display_name":"Acme Two"}`))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-panic")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	crash.armed.Store(true)
	first := send()
	if crash.armed.Load() {
		t.Fatal("the handler never wrote its audit row; nothing panicked")
	}
	if first.Code != http.StatusInternalServerError || !strings.Contains(first.Body.String(), `"code":"internal_error"`) {
		t.Fatalf("the request that panicked answered %d %s, want 500 internal_error", first.Code, first.Body.String())
	}
	updates := crash.updates.Load()

	retry := send()
	if retry.Code != http.StatusInternalServerError || retry.Header().Get("Idempotent-Replayed") != "true" || retry.Body.String() != first.Body.String() {
		t.Errorf("the retry with the key: %d (replayed %q) %s, want the first request's 500 replayed",
			retry.Code, retry.Header().Get("Idempotent-Replayed"), retry.Body.String())
	}
	if n := crash.updates.Load(); n != updates {
		t.Errorf("the retry updated the customer again (%d updates, want %d): it must run nothing", n, updates)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM customers WHERE external_id = 'idem-panic-1' AND display_name = 'Acme Two'`); n != 1 {
		t.Errorf("the update committed %d times before the panic, want 1", n)
	}
}

// panicAtAuditRow panics when a statement starts inserting an audit row,
// once, after armed is set. It counts the statements that update a customer's
// display name.
type panicAtAuditRow struct {
	armed   atomic.Bool
	updates atomic.Int64
}

func (p *panicAtAuditRow) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	sql := strings.TrimSpace(d.SQL)
	if strings.HasPrefix(sql, "UPDATE customers SET display_name") {
		p.updates.Add(1)
	}
	if strings.HasPrefix(sql, "INSERT INTO audit_log ") && p.armed.CompareAndSwap(true, false) {
		panic("test: panic at the audit row")
	}
	return ctx
}

func (*panicAtAuditRow) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
