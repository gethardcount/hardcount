package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/version"
)

func invokeWithKey(t *testing.T, h http.Handler, tenantID, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	return invokeWithKeyAs(t, h, tenantID, "key_test", key, body)
}

// invokeWithKeyAs sends POST /v1/invoices with key, from the API key keyID,
// in test mode, as authentication leaves the context.
func invokeWithKeyAs(t *testing.T, h http.Handler, tenantID, keyID, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/invoices", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	ctx := auth.WithCaller(req.Context(), auth.Caller{TenantID: tenantID, KeyID: keyID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(postgres.WithLivemode(ctx, false)))
	return rec
}

// seedKey stores a row for key as a test-mode request would, made createdAgo
// before now and expiring expiresIn after it (both Postgres intervals).
func seedKey(t *testing.T, db *postgres.DB, tenantID, key string, fingerprint []byte, status int, body, createdAgo, expiresIn string) {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO idempotency_keys (key, tenant_id, http_method, http_path, request_fingerprint, status_code, response_body, created_at, expires_at)
		 VALUES ($1, $2, 'POST', '/v1/invoices', $3, $4, $5, now() - $6::interval, now() + $7::interval)`,
		key, tenantID, fingerprint, status, []byte(body), createdAgo, expiresIn); err != nil {
		t.Fatalf("seed %s: %v", key, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// seedExpiredKey stores a row for key made 25 hours ago and expired an hour
// ago, which the cleanup job has not deleted yet. Its fingerprint is another
// body's, so a replay of it would be a 422 rather than the new request's 201.
func seedExpiredKey(t *testing.T, db *postgres.DB, tenantID, key string, status int) {
	t.Helper()
	old := fingerprintRequest("POST", "/v1/invoices", "key:key_test", []byte(`{"amount":5}`))
	seedKey(t, db, tenantID, key, old, status, `{"id":"old"}`, "25 hours", "-1 hour")
}

// createHandler stands in for a create route: it decodes the body as every
// Hardcount handler does, counts the runs that got past the decode, and
// answers 201.
func createHandler(runs *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Amount int64 `json:"amount"`
		}
		if !respond.DecodeStrict(w, r, &in) {
			return
		}
		runs.Add(1)
		respond.JSON(w, r, http.StatusCreated, map[string]any{"id": "new", "amount": in.Amount})
	})
}

// keyReads counts the reads of a key's row by a request that lost the
// reserve (readKey), and closes first on the first one.
type keyReads struct {
	n     atomic.Int64
	once  sync.Once
	first chan struct{}
}

func (k *keyReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(d.SQL), "SELECT status_code") {
		k.n.Add(1)
		k.once.Do(func() { close(k.first) })
	}
	return ctx
}
func (*keyReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// tracedDB is a store on the test database that counts the reads of a key's
// row. Call it after SetupTestDB.
func tracedDB(t *testing.T) (*postgres.DB, *keyReads) {
	t.Helper()
	reads := &keyReads{first: make(chan struct{})}
	return testutil.OpenTracedDB(t, reads), reads
}

// heldRun stands in for a create route whose first run holds until release
// is closed, so a test can send the key again while that request still
// runs. Every run answers 201 {"id":"first"}; runs counts them.
type heldRun struct {
	entered, release chan struct{}
	runs             atomic.Int64
}

func newHeldRun() *heldRun {
	return &heldRun{entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *heldRun) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if h.runs.Add(1) == 1 {
		close(h.entered)
		<-h.release
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"id":"first"}`))
}

// raceOneKey sends two requests with one key at once. The handler that runs
// first holds its claim until the other request reads the key's row, so the
// two always meet. It returns both answers and how many times the handler
// ran.
func raceOneKey(t *testing.T, tenantID, key string) ([2]*httptest.ResponseRecorder, int64) {
	t.Helper()
	db, reads := tracedDB(t)
	var runs atomic.Int64
	handler := Idempotency(db, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if runs.Add(1) == 1 {
			select {
			case <-reads.first:
			case <-time.After(10 * time.Second):
				t.Error("the second request never read the key")
			}
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"new"}`))
	}))
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		recs  [2]*httptest.ResponseRecorder
	)
	for i := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recs[i] = invokeWithKey(t, handler, tenantID, key, `{"amount":100}`)
		}()
	}
	close(start)
	wg.Wait()
	return recs, runs.Load()
}

// checkRanOnce fails unless the handler ran once: one answer fresh, the other
// the new answer replayed or a 409, never a second run or an older answer.
func checkRanOnce(t *testing.T, recs [2]*httptest.ResponseRecorder, runs int64) {
	t.Helper()
	if runs != 1 {
		t.Fatalf("handler ran %d times, want exactly 1", runs)
	}
	fresh := 0
	for i, rec := range recs {
		replayed := rec.Header().Get("Idempotent-Replayed") == "true"
		switch {
		case rec.Code == http.StatusCreated && !replayed:
			fresh++
		case rec.Code == http.StatusCreated && replayed:
			if !strings.Contains(rec.Body.String(), `"new"`) {
				t.Errorf("request %d replayed %s, want the new request's answer", i, rec.Body.String())
			}
		case rec.Code == http.StatusConflict:
		default:
			t.Errorf("request %d: got %d (replayed %v), want 201 or 409", i, rec.Code, replayed)
		}
	}
	if fresh != 1 {
		t.Fatalf("%d requests ran fresh, want 1", fresh)
	}
}

// Every answer is stored under its key and replayed, a 400 written after the
// handler read its body and a 402 included, except a refusal of the caller (401, 403),
// a 409, a 422 and a 503, which free the key for a second run. A replay keeps
// the status, the body and Hardcount-Version, and sets Idempotent-Replayed.
func TestIdempotency_StoresEveryAnswerExcept401_403_409_422And503(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Statuses")
	for _, tc := range []struct {
		status int
		stored bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusUnauthorized, false},
		{http.StatusPaymentRequired, true}, // a declined card: a new key charges again
		{http.StatusForbidden, false},
		{http.StatusNotFound, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusConflict, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusServiceUnavailable, false},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			var runs atomic.Int64
			handler := Idempotency(db, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Amount int64 `json:"amount"`
				}
				if !respond.DecodeStrict(w, r, &in) {
					return
				}
				runs.Add(1)
				respond.Error(w, r, tc.status, "test_status", "answered "+strconv.Itoa(tc.status))
			}))
			key := "idem-status-" + strconv.Itoa(tc.status)
			first := invokeWithKey(t, handler, tenantID, key, `{"amount":100}`)
			again := invokeWithKey(t, handler, tenantID, key, `{"amount":100}`)

			wantRuns := int64(2)
			if tc.stored {
				wantRuns = 1
			}
			if first.Code != tc.status || again.Code != tc.status || runs.Load() != wantRuns {
				t.Fatalf("answers %d then %d with %d handler runs, want %d twice with %d", first.Code, again.Code, runs.Load(), tc.status, wantRuns)
			}
			if first.Header().Get("Idempotent-Replayed") != "" {
				t.Error("the first answer is marked replayed")
			}
			if replayed := again.Header().Get("Idempotent-Replayed") == "true"; replayed != tc.stored {
				t.Fatalf("second answer replayed = %v, want %v", replayed, tc.stored)
			}
			if tc.stored && (again.Body.String() != first.Body.String() || again.Header().Get("Hardcount-Version") != version.Version) {
				t.Errorf("replay: body %s, Hardcount-Version %q; want %s and %q",
					again.Body.String(), again.Header().Get("Hardcount-Version"), first.Body.String(), version.Version)
			}
		})
	}
}

// Two requests with one key at the same time run the handler once: the other
// replays the answer or gets 409, never a second run of the side effect.
func TestIdempotency_ConcurrentSameKey_RunsOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Concurrent")
	recs, runs := raceOneKey(t, tenantID, "idem-concurrent")
	checkRanOnce(t, recs, runs)
}

// A retry of a request that is still running gets 409 conflict_idempotency
// without waiting for it. The proof is in the structure: the retry answers
// while the first request is still held, after one read of the key's row,
// and the handler does not run for it.
func TestIdempotency_RetryWhileRunning_AnswersConflictAtOnce(t *testing.T) {
	setup := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, setup, "Idempotency Retry While Running")
	db, reads := tracedDB(t)
	held := newHeldRun()
	handler := Idempotency(db, nil)(held)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- invokeWithKey(t, handler, tenantID, "idem-running", `{"amount":100}`) }()
	<-held.entered

	retry := invokeWithKey(t, handler, tenantID, "idem-running", `{"amount":100}`)
	if retry.Code != http.StatusConflict || !strings.Contains(retry.Body.String(), `"code":"conflict_idempotency"`) {
		t.Errorf("retry while the first request runs: %d %s, want 409 conflict_idempotency", retry.Code, retry.Body.String())
	}
	if n := reads.n.Load(); n != 1 {
		t.Errorf("the retry read the key's row %d times, want once", n)
	}
	close(held.release)
	if rec := <-first; rec.Code != http.StatusCreated {
		t.Errorf("first request: %d, want 201", rec.Code)
	}
	if n := held.runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want 1", n)
	}
}

// The retry a client sends after that 409: once the first request has stored
// its answer, the same request with the key gets the answer replayed. The
// 409 left the key as it was, and the handler ran once in all.
func TestIdempotency_RetryAfterTheAnswerIsStored_Replays(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Retry After Answer")
	held := newHeldRun()
	handler := Idempotency(db, nil)(held)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- invokeWithKey(t, handler, tenantID, "idem-stored", `{"amount":100}`) }()
	<-held.entered
	if early := invokeWithKey(t, handler, tenantID, "idem-stored", `{"amount":100}`); early.Code != http.StatusConflict {
		t.Errorf("retry while the first request runs: %d %s, want 409", early.Code, early.Body.String())
	}
	close(held.release)
	if rec := <-first; rec.Code != http.StatusCreated {
		t.Fatalf("first request: %d, want 201", rec.Code)
	}

	got := invokeWithKey(t, handler, tenantID, "idem-stored", `{"amount":100}`)
	if got.Code != http.StatusCreated || got.Header().Get("Idempotent-Replayed") != "true" || got.Body.String() != `{"id":"first"}` {
		t.Errorf("retry after the answer was stored: %d (replayed %q) %s, want the first 201 replayed", got.Code, got.Header().Get("Idempotent-Replayed"), got.Body.String())
	}
	if n := held.runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want 1", n)
	}
}

// A reservation whose owner died mid-request (pending, older than
// idempotencyOrphanAfter) answers conflict_idempotency_unresolved and runs
// nothing: its side effect may have committed. A younger pending
// reservation may still be running, so it answers conflict_idempotency.
func TestIdempotency_OrphanedReservation_AnswersUnresolved(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Orphan")
	fp := fingerprintRequest("POST", "/v1/invoices", "key:key_test", []byte(`{"amount":100}`))
	var calls atomic.Int64
	handler := Idempotency(db, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	for _, tc := range []struct {
		key         string
		reservedAgo time.Duration
		wantCode    string
	}{
		{"idem-orphan", idempotencyOrphanAfter + time.Minute, "conflict_idempotency_unresolved"},
		{"idem-young", idempotencyOrphanAfter - time.Minute, "conflict_idempotency"},
	} {
		seedKey(t, db, tenantID, tc.key, fp, statusPending, "", strconv.Itoa(int(tc.reservedAgo.Seconds()))+" seconds", "24 hours")
		rec := invokeWithKey(t, handler, tenantID, tc.key, `{"amount":100}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"`+tc.wantCode+`"`) {
			t.Errorf("pending reservation made %s ago: %d %s, want 409 %s", tc.reservedAgo, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran %d times on a pending reservation", calls.Load())
	}
}

// Another caller that sends a key whose request is still running gets 422
// idempotency_error, never the 409 the request's own caller gets, so it
// cannot learn whether that request has ended, or how.
func TestIdempotency_AnotherCallerGets422WhileTheKeyIsPending(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Pending Other Caller")
	held := newHeldRun()
	handler := Idempotency(db, nil)(held)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- invokeWithKeyAs(t, handler, tenantID, "key_a", "idem-pending", `{"amount":100}`) }()
	<-held.entered

	other := invokeWithKeyAs(t, handler, tenantID, "key_b", "idem-pending", `{"amount":100}`)
	if other.Code != http.StatusUnprocessableEntity || !strings.Contains(other.Body.String(), "idempotency_error") {
		t.Errorf("another caller: %d %s, want 422 idempotency_error", other.Code, other.Body.String())
	}
	close(held.release)
	if rec := <-first; rec.Code != http.StatusCreated {
		t.Errorf("first request: %d, want 201", rec.Code)
	}
	if n := held.runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want 1", n)
	}
}

// A stored row with no fingerprint, or an empty one, matches no request: it
// answers 422 and never replays its body.
func TestIdempotency_RowWithoutFingerprintIsAMismatch(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency No Fingerprint")
	handler := Idempotency(db, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the handler ran for a key that is already stored")
		w.WriteHeader(http.StatusCreated)
	}))
	for key, fingerprint := range map[string][]byte{"idem-null-fp": nil, "idem-empty-fp": {}} {
		seedKey(t, db, tenantID, key, fingerprint, http.StatusCreated, `{"id":"stored"}`, "0 seconds", "24 hours")
		rec := invokeWithKey(t, handler, tenantID, key, `{"amount":100}`)
		if rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "stored") {
			t.Errorf("%s: %d %s, want 422 without the stored body", key, rec.Code, rec.Body.String())
		}
	}
}

// A body the handler refused as unreadable frees the key: the corrected
// request with the same key runs, and a retry of it replays its 201.
func TestIdempotency_UnreadableBodyIsNotStored(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Unreadable Body")
	var runs atomic.Int64
	handler := Idempotency(db, nil)(createHandler(&runs))

	if first := invokeWithKey(t, handler, tenantID, "idem-malformed", `{`); first.Code != http.StatusBadRequest || !strings.Contains(first.Body.String(), "invalid JSON body") {
		t.Fatalf("malformed body: %d %s, want 400 invalid JSON body", first.Code, first.Body.String())
	}
	if fixed := invokeWithKey(t, handler, tenantID, "idem-malformed", `{"amount":100}`); fixed.Code != http.StatusCreated || fixed.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("corrected request with the same key: %d (replayed %q), want a fresh 201", fixed.Code, fixed.Header().Get("Idempotent-Replayed"))
	}
	if retry := invokeWithKey(t, handler, tenantID, "idem-malformed", `{"amount":100}`); retry.Code != http.StatusCreated || retry.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("retry of the corrected request: %d (replayed %q), want the stored 201", retry.Code, retry.Header().Get("Idempotent-Replayed"))
	}
	// The body is part of what a key stands for: the same key with another
	// amount is refused, never answered with the stored 201.
	changed := invokeWithKey(t, handler, tenantID, "idem-malformed", `{"amount":200}`)
	if changed.Code != http.StatusUnprocessableEntity || !strings.Contains(changed.Body.String(), "idempotency_error") || strings.Contains(changed.Body.String(), `"amount":100`) {
		t.Fatalf("same key, another body: %d %s, want 422 idempotency_error with none of the stored answer", changed.Code, changed.Body.String())
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("handler ran %d times past the decode, want 1", got)
	}
}

// An expired key is absent: a request that reuses it runs as new though the
// cleanup job has not deleted the row, whether the row held an answer or a
// pending reservation, and its answer is stored for a fresh 24 hours.
func TestIdempotency_ExpiredKeyRunsAsNew(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Expired Key")
	for _, tc := range []struct {
		key    string
		status int
	}{
		{"idem-expired-answer", http.StatusCreated},
		{"idem-expired-pending", statusPending},
	} {
		t.Run(tc.key, func(t *testing.T) {
			seedExpiredKey(t, db, tenantID, tc.key, tc.status)
			var runs atomic.Int64
			handler := Idempotency(db, nil)(createHandler(&runs))

			rec := invokeWithKey(t, handler, tenantID, tc.key, `{"amount":100}`)
			if rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replayed") != "" || !strings.Contains(rec.Body.String(), `"new"`) {
				t.Fatalf("reused expired key: %d (replayed %q) %s, want a fresh 201", rec.Code, rec.Header().Get("Idempotent-Replayed"), rec.Body.String())
			}
			if retry := invokeWithKey(t, handler, tenantID, tc.key, `{"amount":100}`); retry.Code != http.StatusCreated || retry.Header().Get("Idempotent-Replayed") != "true" {
				t.Fatalf("retry: %d (replayed %q), want the new 201 replayed", retry.Code, retry.Header().Get("Idempotent-Replayed"))
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler ran %d times, want 1", got)
			}

			ctx := postgres.WithLivemode(context.Background(), false)
			tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
			if err != nil {
				t.Fatal(err)
			}
			defer postgres.Rollback(tx)
			var ageSec, leftSec float64
			if err := tx.QueryRowContext(ctx, `SELECT extract(epoch FROM now() - created_at), extract(epoch FROM expires_at - now())
				FROM idempotency_keys WHERE tenant_id = $1 AND key = $2`, tenantID, tc.key).Scan(&ageSec, &leftSec); err != nil {
				t.Fatalf("read key: %v", err)
			}
			if ageSec > 60 || leftSec < 23*3600 {
				t.Fatalf("key row is %.0fs old with %.0fs left, want a new row with about 24h left", ageSec, leftSec)
			}
		})
	}
}

// Two requests that reuse one expired key at once: taking over the expired
// row is the serialization point, so the handler runs once, and the other
// request never gets the expired row's answer.
func TestIdempotency_ExpiredKey_ConcurrentReuseRunsOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Expired Concurrent")
	seedExpiredKey(t, db, tenantID, "idem-expired-race", http.StatusCreated)
	recs, runs := raceOneKey(t, tenantID, "idem-expired-race")
	checkRanOnce(t, recs, runs)
}

// A retry sent while the request that took over an expired key still runs
// gets 409 conflict_idempotency, never the expired row's {"id":"old"}:
// taking over the row marks it pending again. Once that request has stored
// its answer, the retry gets the new one.
func TestIdempotency_ExpiredKey_RetryWhileRunningNeverGetsTheOldAnswer(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Expired Retry")
	const key = "idem-expired-running"
	seedExpiredKey(t, db, tenantID, key, http.StatusCreated)
	held := newHeldRun()
	handler := Idempotency(db, nil)(held)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- invokeWithKey(t, handler, tenantID, key, `{"amount":100}`) }()
	<-held.entered
	if got := invokeWithKey(t, handler, tenantID, key, `{"amount":100}`); got.Code != http.StatusConflict ||
		!strings.Contains(got.Body.String(), `"code":"conflict_idempotency"`) || strings.Contains(got.Body.String(), "old") {
		t.Errorf("retry while the request runs: %d %s, want 409 conflict_idempotency and none of the expired answer", got.Code, got.Body.String())
	}
	close(held.release)
	if rec := <-first; rec.Code != http.StatusCreated {
		t.Fatalf("first request: %d, want 201", rec.Code)
	}

	if got := invokeWithKey(t, handler, tenantID, key, `{"amount":100}`); got.Code != http.StatusCreated || got.Header().Get("Idempotent-Replayed") != "true" || got.Body.String() != `{"id":"first"}` {
		t.Fatalf("retry after the request ended: %d (replayed %q) %s, want the new 201 replayed", got.Code, got.Header().Get("Idempotent-Replayed"), got.Body.String())
	}
}

// The route's time limit still ends a request sent with a key: its handler
// runs free of the client's hang-up, not of the deadline. The 504 is stored,
// and the retry with the key gets it replayed without running again.
func TestIdempotency_RouteTimeoutStillEndsTheHandler(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Route Timeout")
	var runs atomic.Int64
	handler := requesttest.Root(Idempotency(db, nil)(Timeout(50 * time.Millisecond)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		<-r.Context().Done()
	}))))

	first := invokeWithKey(t, handler, tenantID, "idem-timeout", `{"amount":100}`)
	if first.Code != http.StatusGatewayTimeout {
		t.Fatalf("first request: %d %s, want 504", first.Code, first.Body.String())
	}
	retry := invokeWithKey(t, handler, tenantID, "idem-timeout", `{"amount":100}`)
	if retry.Code != http.StatusGatewayTimeout || retry.Header().Get("Idempotent-Replayed") != "true" || retry.Body.String() != first.Body.String() {
		t.Errorf("retry: %d (replayed %q) %s, want the stored 504 replayed", retry.Code, retry.Header().Get("Idempotent-Replayed"), retry.Body.String())
	}
	if n := runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want 1", n)
	}
}

// A request past its limit ends, and its answer is still stored: a retry with
// the key gets it without running again. The limit here is a run's around the
// request, which the guard's own cannot outlast.
func TestIdempotency_RequestLimitEndsTheHandler_AnswerIsStored(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Request Limit")
	var runs atomic.Int64
	create := createHandler(&runs)
	guarded := Idempotency(db, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("the request ran past its limit")
		}
		create.ServeHTTP(w, r)
	}))
	handler := requesttest.Root(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := run.Detach(r.Context(), 300*time.Millisecond)
		defer cancel()
		guarded.ServeHTTP(w, r.WithContext(ctx))
	}))

	first := invokeWithKey(t, handler, tenantID, "idem-limit", `{"amount":100}`)
	retry := invokeWithKey(t, handler, tenantID, "idem-limit", `{"amount":100}`)
	if retry.Header().Get("Idempotent-Replayed") != "true" || retry.Code != first.Code || retry.Body.String() != first.Body.String() {
		t.Errorf("retry: %d %s, want the first answer (%d) replayed", retry.Code, retry.Body.String(), first.Code)
	}
	if n := runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want 1", n)
	}
}

// After a panic the key keeps a 500 internal_error, whatever the handler had
// written, so a retry gets the 500 at once and runs nothing. The panic still
// goes up to the Recoverer, which logs it. When the store fails, the key stays
// pending, and a retry gets 409 conflict_idempotency.
func TestIdempotency_HandlerPanic_KeyKeepsA500(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Idempotency Panic")
	logs := &recordingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	doomed := testutil.OpenTracedDB(t, nil)
	write := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	cases := []struct {
		name        string
		store       *postgres.DB
		beforePanic http.HandlerFunc
		firstCode   int
		retryCode   int
		retryError  string
	}{
		{"nothing written", db, func(http.ResponseWriter, *http.Request) {}, 500, 500, "internal_error"},
		{"part of a 201 written", db, write(201, `{"id":"pa`), 201, 500, "internal_error"},
		{"a 422, which frees the key when the handler returns", db, write(422, `{}`), 422, 500, "internal_error"},
		{"the store fails", doomed, func(http.ResponseWriter, *http.Request) { _ = doomed.Pool.Close() }, 500, 409, "conflict_idempotency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var runs atomic.Int64
			// The router's order: the Recoverer outside, then Idempotency.
			chain := func(store *postgres.DB) http.Handler {
				return requesttest.Root(Recoverer(rawPath)(Idempotency(store, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					runs.Add(1)
					tc.beforePanic(w, r)
					panic("boom")
				}))))
			}
			key := "idem-panic " + tc.name
			first := invokeWithKey(t, chain(tc.store), tenantID, key, `{"amount":100}`)
			if first.Code != tc.firstCode {
				t.Fatalf("first request: %d %s, want %d", first.Code, first.Body.String(), tc.firstCode)
			}
			retry := invokeWithKey(t, chain(db), tenantID, key, `{"amount":100}`)
			if retry.Code != tc.retryCode || !strings.Contains(retry.Body.String(), `"code":"`+tc.retryError+`"`) {
				t.Errorf("retry: %d %s, want %d %s", retry.Code, retry.Body.String(), tc.retryCode, tc.retryError)
			}
			if replayed := retry.Header().Get("Idempotent-Replayed") == "true"; replayed != (tc.retryCode == 500) {
				t.Errorf("retry: Idempotent-Replayed is %v", replayed)
			}
			if first.Code == 500 && retry.Code == 500 && first.Body.String() != retry.Body.String() {
				t.Errorf("the first client read %s and the retry %s, want the same body", first.Body.String(), retry.Body.String())
			}
			if n := runs.Load(); n != 1 {
				t.Errorf("the handler ran %d times, want 1", n)
			}
		})
	}
	logged := 0
	for _, rec := range logs.records {
		if rec.Message == "handler panic" {
			logged++
		}
	}
	if logged != len(cases) {
		t.Errorf("the Recoverer logged %d panics, want %d: each panic goes on up", logged, len(cases))
	}
}
