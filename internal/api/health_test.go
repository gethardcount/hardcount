package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// pingConnector is a database/sql connector whose Connect either fails with
// err or hands back a do-nothing connection, so the readiness handler's ping
// can be driven both ways without a database.
type pingConnector struct{ err error }

func (c pingConnector) Connect(context.Context) (driver.Conn, error) {
	if c.err != nil {
		return nil, c.err
	}
	return pingConn{}, nil
}
func (c pingConnector) Driver() driver.Driver { return nil }

type pingConn struct{}

func (pingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (pingConn) Close() error                        { return nil }
func (pingConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

// Readiness answers 200 with only the api and database checks, and a failed
// database ping 503 with a fixed word in the body, never the driver's error,
// which names the database user, database and host.
func TestReadiness_AFailedPingIs503WithNoDetail(t *testing.T) {
	get := func(t *testing.T, c pingConnector) (int, string) {
		t.Helper()
		pool := sql.OpenDB(c)
		t.Cleanup(func() { _ = pool.Close() })
		rec := httptest.NewRecorder()
		handleDeepHealth(postgres.NewDB(pool))(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	if code, body := get(t, pingConnector{}); code != http.StatusOK || body != `{"checks":{"api":"ok","database":"ok"},"status":"ok"}` {
		t.Errorf("database up: %d %s", code, body)
	}
	const detail = "failed to connect to `user=hardcount_app database=hardcount`: 10.0.0.7:5432: connection refused"
	if code, body := get(t, pingConnector{err: errors.New(detail)}); code != http.StatusServiceUnavailable || body != `{"checks":{"api":"ok","database":"error"},"status":"degraded"}` {
		t.Errorf("database down: %d %s, want 503 with the fixed word \"error\"", code, body)
	}
}

// TestHealth_AnswersOKWithoutADatabase runs /health on a server with no
// database: liveness must not read it.
func TestHealth_AnswersOKWithoutADatabase(t *testing.T) {
	rec := httptest.NewRecorder()
	newTestServer().ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type: got %q, want application/json", ct)
	}
	var body map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body["status"] != "ok" {
		t.Errorf("body: got %v", body)
	}
}
