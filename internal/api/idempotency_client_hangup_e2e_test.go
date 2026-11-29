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

// TestE2E_IdempotencyKey_ClientHangUp_RequestRunsToItsEnd: a client that
// drops a request it sent with an Idempotency-Key does not stop it. net/http
// cancels the request's context when the client goes; the handler's write
// commits anyway, its real answer is stored, and the retry with the key gets
// that answer replayed. If the cancel reached the handler, its write would
// fail, a 500 would be stored, and every retry with the key would get the 500
// for 24 hours.
//
// The test cancels the request's context as the handler starts its INSERT,
// as net/http would if the client hung up then.
func TestE2E_IdempotencyKey_ClientHangUp_RequestRunsToItsEnd(t *testing.T) {
	testutil.SetupTestDB(t)
	hangUp := &hangUpAtInsert{table: "customers"}
	db := testutil.OpenTracedDB(t, hangUp)
	t.Setenv("HARDCOUNT_BOOTSTRAP_TOKEN", "idem-hangup-bootstrap")
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	const email, password = "owner@idem-hangup.test", "idem-hangup-pw-12"
	flowBootstrap(t, ts, "idem-hangup-bootstrap", email, password)
	owner := login(t, ts, email, password)
	created := flowDo(t, ts, "POST", "/v1/api-keys", flowReq{cookie: owner, body: map[string]any{"name": "hang-up key", "key_type": "secret"}}).
		want(t, 201, "create a secret key")
	secret := flowStr(created.body, "raw_key")

	send := func(ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/customers",
			strings.NewReader(`{"external_id":"idem-hangup-1","display_name":"Acme"}`))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-hangup")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	ctx, hangUpNow := context.WithCancel(t.Context())
	hangUp.cancel = hangUpNow
	hangUp.armed.Store(true)
	first := send(ctx)
	if hangUp.armed.Load() {
		t.Fatal("the handler never started its INSERT; the test cancelled nothing")
	}
	if first.Code != http.StatusCreated {
		t.Errorf("the request whose client hung up answered %d %s, want 201: the client's cancel reached the handler", first.Code, first.Body.String())
	}

	retry := send(t.Context())
	if retry.Code != http.StatusCreated || retry.Header().Get("Idempotent-Replayed") != "true" || retry.Body.String() != first.Body.String() {
		t.Errorf("the retry with the key: %d (replayed %q) %s, want the first request's 201 replayed",
			retry.Code, retry.Header().Get("Idempotent-Replayed"), retry.Body.String())
	}
	if n := flowCount(t, db, `SELECT count(*) FROM customers WHERE external_id = 'idem-hangup-1'`); n != 1 {
		t.Errorf("%d customers made, want 1", n)
	}
}

// hangUpAtInsert calls cancel when a statement starts inserting into table,
// once, after armed is set.
type hangUpAtInsert struct {
	table  string
	cancel context.CancelFunc
	armed  atomic.Bool
}

func (h *hangUpAtInsert) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(d.SQL), "INSERT INTO "+h.table+" ") && h.armed.CompareAndSwap(true, false) {
		h.cancel()
	}
	return ctx
}

func (*hangUpAtInsert) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
