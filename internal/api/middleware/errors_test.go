package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
)

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct{ Type, Code string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not the JSON envelope: %q", rec.Body.String())
	}
	return body.Error.Code
}

// rawPath is the path function for tests whose paths hold no secret.
func rawPath(r *http.Request) string { return r.URL.Path }

// A panic answers the JSON 500, not chi's empty one, also to a client that
// sends Connection: Upgrade: no route upgrades a connection.
func TestRecoverer_PanicAnswersTheEnvelope(t *testing.T) {
	h := requesttest.Root(Recoverer(rawPath)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })))
	for _, connection := range []string{"", "Upgrade"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Connection", connection)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "internal_error" {
			t.Errorf("panic with Connection %q = %d %q, want 500 internal_error", connection, rec.Code, rec.Body.String())
		}
	}
}

// A panic after the handler started its answer leaves that answer alone.
func TestRecoverer_PanicAfterWriteKeepsTheAnswer(t *testing.T) {
	h := requesttest.Root(Recoverer(rawPath)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"x"}`))
		panic("late")
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusCreated || rec.Body.String() != `{"id":"x"}` {
		t.Errorf("late panic = %d %q, want the 201 body untouched", rec.Code, rec.Body.String())
	}
}

// net/http's abort sentinel is passed on, not turned into a 500.
func TestRecoverer_RepanicsAbortHandler(t *testing.T) {
	h := requesttest.Root(Recoverer(rawPath)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })))
	defer func() {
		if r := recover(); r != http.ErrAbortHandler { //nolint:errorlint // the sentinel itself
			t.Errorf("recovered %v, want http.ErrAbortHandler re-panicked", r)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

// An error of the request's own deadline answers 504. One of a shorter limit, one
// of another kind and one of a canceled request stay a 500.
func TestTimeout_AnErrorOfTheRequestsDeadlineIs504(t *testing.T) {
	inner := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		<-ctx.Done()
		return fmt.Errorf("read the key: %w", ctx.Err())
	}
	cut := func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("read the customer: %w", ctx.Err())
	}
	other := func(ctx context.Context) error {
		<-ctx.Done()
		return errors.New("no such column")
	}
	gone := func(context.Context) error { return context.DeadlineExceeded }
	for _, tc := range []struct {
		name   string
		limit  time.Duration
		hangUp bool
		do     func(context.Context) error
		want   int
		code   string
	}{
		{"the request's limit", 10 * time.Millisecond, false, cut, http.StatusGatewayTimeout, "timeout"},
		{"a shorter limit", time.Minute, false, inner, http.StatusInternalServerError, "internal_error"},
		{"another error after it", 10 * time.Millisecond, false, other, http.StatusInternalServerError, "internal_error"},
		{"a deadline error of a canceled request", time.Minute, true, gone, http.StatusInternalServerError, "internal_error"},
	} {
		h := requesttest.Root(Timeout(tc.limit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			respond.FromError(w, r, tc.do(r.Context()), "customer")
		})))
		ctx, cancel := context.WithCancel(t.Context())
		if tc.hangUp {
			cancel()
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
		cancel()
		if rec.Code != tc.want || errorCode(t, rec) != tc.code {
			t.Errorf("%s: %d %s, want %d %s", tc.name, rec.Code, rec.Body.String(), tc.want, tc.code)
		}
	}
}

// A handler that runs out of time before writing gets the JSON 504; one
// that answered in time keeps its answer.
func TestTimeout_AnswersTheEnvelopeOnlyWhenNothingWasWritten(t *testing.T) {
	slow := requesttest.Root(Timeout(10 * time.Millisecond)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})))
	rec := httptest.NewRecorder()
	slow.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusGatewayTimeout || errorCode(t, rec) != "timeout" {
		t.Errorf("slow handler = %d %q, want 504 timeout", rec.Code, rec.Body.String())
	}

	wroteThenSlow := requesttest.Root(Timeout(10 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		<-r.Context().Done()
	})))
	rec = httptest.NewRecorder()
	wroteThenSlow.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Errorf("answered handler = %d %q, want its 200 untouched", rec.Code, rec.Body.String())
	}
}
