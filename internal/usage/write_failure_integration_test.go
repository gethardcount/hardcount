package usage_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestIngest_FailedWriteAnswers503_TheRetryWritesOnce: when the usage store
// fails the write itself, at its begin, its insert or its commit, the single
// and batch doors answer 503 ingest_unavailable with Retry-After, the body
// holds none of the error, and nothing is written. The retry of the same
// events then writes each once. A tracer on the usage store's connections
// cancels the stage's statement, as a dropped connection would; the lookups
// run on another connection pool.
func TestIngest_FailedWriteAnswers503_TheRetryWritesOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, "Ingest Write Failure")
	insertTestCustomer(t, db, tenantID, "cus_write_fail")
	insertTestMeter(t, db, tenantID, "mtr_write_fail", "api_call_wf")
	fail := &failStage{}
	h := usage.NewHandler(
		usage.NewService(usage.NewPostgresStore(testutil.OpenTracedDB(t, fail))),
		customer.NewPostgresStore(db),
		pricing.NewService(pricing.NewPostgresStore(db)),
	)
	ctx := auth.WithTenantID(postgres.WithLivemode(context.Background(), false), tenantID)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.Routes().ServeHTTP(rec, req)
		return rec
	}
	event := func(key string) string {
		return `{"external_customer_id":"cus_write_fail","event_name":"api_call_wf","quantity":1,"idempotency_key":"` + key + `"}`
	}
	stored := func(prefix string) int {
		tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM usage_events WHERE idempotency_key LIKE $1`, prefix+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, stage := range []string{"begin", "insert", "commit"} {
		for _, door := range []string{"single", "batch"} {
			t.Run(stage+"/"+door, func(t *testing.T) {
				prefix := "wf-" + stage + "-" + door + "-"
				path, body, want := "/", event(prefix+"0"), 1
				if door == "batch" {
					path, body, want = "/batch", "["+event(prefix+"0")+","+event(prefix+"1")+"]", 2
				}

				fail.arm(stage)
				rec := post(path, body)
				if !fail.disarm() {
					t.Fatalf("the store's %s never ran; the test failed nothing", stage)
				}
				var got struct {
					Error struct{ Code, Message string } `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("failed write: %d %q is not a JSON error: %v", rec.Code, rec.Body.String(), err)
				}
				if rec.Code != http.StatusServiceUnavailable || got.Error.Code != "ingest_unavailable" || rec.Header().Get("Retry-After") != "1" {
					t.Errorf("failed write: %d (Retry-After %q) %s, want 503 ingest_unavailable with Retry-After 1",
						rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
				}
				if got.Error.Message != usage.IngestUnavailableMessage {
					t.Errorf("the body carries more than the fixed message: %s", rec.Body.String())
				}
				if n := stored(prefix); n != 0 {
					t.Fatalf("the failed write left %d events, want 0", n)
				}

				if retry := post(path, body); retry.Code != http.StatusCreated {
					t.Fatalf("retry: %d %s, want 201", retry.Code, retry.Body.String())
				}
				if n := stored(prefix); n != want {
					t.Errorf("after the retry %d events are stored, want %d", n, want)
				}
			})
		}
	}
}

// failStage fails one stage of the usage store's write while armed: every
// begin (database/sql retries a begin on a bad connection), the usage INSERT,
// or the commit after it. It fails a statement by handing pgx a cancelled
// context, so the statement never reaches Postgres.
type failStage struct {
	mu       sync.Mutex
	stage    string
	inserted bool
	fired    bool
}

func (f *failStage) arm(stage string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stage, f.inserted, f.fired = stage, false, false
}

// disarm stops failing and reports whether the stage was failed.
func (f *failStage) disarm() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stage = ""
	return f.fired
}

func (f *failStage) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	sql := strings.TrimSpace(d.SQL)
	insert := strings.Contains(sql, "INSERT INTO usage_events")
	var hit bool
	switch f.stage {
	case "begin":
		hit = strings.HasPrefix(sql, "begin")
	case "insert":
		hit = insert
	case "commit":
		hit = f.inserted && sql == "commit"
	}
	if insert {
		f.inserted = true
	}
	if !hit {
		return ctx
	}
	f.fired = true
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	return cancelled
}

func (*failStage) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
