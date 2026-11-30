package usage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// canceledAggStore fails Aggregate the way a query does once its request's
// client has disconnected: with context.Canceled.
type canceledAggStore struct{ *memStore }

func (canceledAggStore) Aggregate(context.Context, ListFilter) (Aggregate, error) {
	return Aggregate{}, context.Canceled
}

// TestUsageAggregate_ClientGoneLogsAtWarn: when the dashboard's client leaves
// while the usage totals are loading, the failed query is logged at WARN, not
// ERROR. The same failure on a live request stays at ERROR.
// Mutation-verify: log with slog.ErrorContext in aggregate → the client-gone
// case logs at ERROR.
func TestUsageAggregate_ClientGoneLogsAtWarn(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"client went away", gone, "WARN"},
		{"same failure, request still live", context.Background(), "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			h := NewHandler(NewService(canceledAggStore{newMemStore()}), &stubCustomers{}, &stubMeters{})
			ctx := auth.WithTenantID(tc.ctx, "tnt_test")
			req := httptest.NewRequest(http.MethodGet, "/v1/usage/aggregate", nil).WithContext(ctx)
			h.aggregate(httptest.NewRecorder(), req)

			var entry map[string]any
			if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
				t.Fatalf("want exactly one JSON log line, got %q: %v", buf.String(), err)
			}
			if entry["level"] != tc.want {
				t.Errorf("logged level %v, want %s", entry["level"], tc.want)
			}
		})
	}
}

// canceledWriteStore fails the write the way it fails once its request's
// client has disconnected: with context.Canceled.
type canceledWriteStore struct{ *memStore }

func (canceledWriteStore) IngestAudited(context.Context, string, domain.UsageEvent, func(*sql.Tx, domain.UsageEvent) error) (domain.UsageEvent, error) {
	return domain.UsageEvent{}, context.Canceled
}

// TestUsageIngest_FailedWriteLogsAtWarnWhenTheClientLeft: a write that failed
// because the client left answers the same 503, and is logged at WARN, not
// ERROR. The same failure on a live request stays at ERROR.
func TestUsageIngest_FailedWriteLogsAtWarnWhenTheClientLeft(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"client went away", gone, "WARN"},
		{"same failure, request still live", context.Background(), "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			h := NewHandler(NewService(canceledWriteStore{newMemStore()}), &stubCustomers{}, &stubMeters{})
			body := `{"external_customer_id":"acme","event_name":"api_call","quantity":1,"idempotency_key":"evt_gone"}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			rec := httptest.NewRecorder()
			h.ingest(rec, req.WithContext(auth.WithTenantID(tc.ctx, "tnt_test")))

			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), ingestUnavailableMessage) {
				t.Errorf("%d %s, want the 503 with its message", rec.Code, rec.Body.String())
			}
			var entry map[string]any
			if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
				t.Fatalf("want exactly one JSON log line, got %q: %v", buf.String(), err)
			}
			if entry["level"] != tc.want {
				t.Errorf("logged level %v, want %s", entry["level"], tc.want)
			}
		})
	}
}
