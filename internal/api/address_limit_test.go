package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Sign-in, bootstrap and the public pages share one count for each client
// address: 200 requests, then 429 with Retry-After, on every one of them.
// Another address, and a route that needs a sign-in, are not affected.
func TestAddressLimit_OneCountBeforeSignIn(t *testing.T) {
	t.Setenv("TRUST_PROXY", "")
	srv := newTestServer()
	// A body that is not JSON is refused with 400 after the limit has counted
	// the request and before anything reads the database.
	send := func(path, addr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{"))
		req.RemoteAddr = addr
		// A client cannot get a new count by naming another address.
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	routes := []string{"/v1/auth/login", "/v1/bootstrap", "/v1/public/cost-dashboard/no-such-token/topups"}
	for i := range 200 {
		path := routes[i%len(routes)]
		if got := send(path, "198.51.100.7:4000").Code; got != http.StatusBadRequest {
			t.Fatalf("request %d of 200, to %s: status %d, want 400", i+1, path, got)
		}
	}
	for _, path := range routes {
		rec := send(path, "198.51.100.7:4001")
		// One request comes back every 0.3 seconds, so a slow run can have a
		// few to spend first.
		for i := 0; i < 50 && rec.Code == http.StatusBadRequest; i++ {
			rec = send(path, "198.51.100.7:4001")
		}
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), `"rate_limited"`) {
			t.Errorf("%s over the limit: status %d, Retry-After %q, body %s; want 429 rate_limited after 1 second", path, rec.Code, rec.Header().Get("Retry-After"), rec.Body)
		}
	}
	if got := send("/v1/auth/login", "198.51.100.8:4000").Code; got != http.StatusBadRequest {
		t.Errorf("another address: status %d, want 400", got)
	}
	if got := send("/v1/customers", "198.51.100.7:4000").Code; got != http.StatusUnauthorized {
		t.Errorf("a route that needs a sign-in: status %d, want 401", got)
	}
}

// Behind a trusted proxy the count is for the client the proxy names, so one
// busy client does not use up the requests of everyone behind the proxy.
func TestAddressLimit_CountsTheClientBehindTheProxy(t *testing.T) {
	t.Setenv("TRUST_PROXY", "10.0.0.0/8")
	srv := newTestServer()
	send := func(client string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/auth/login", strings.NewReader("{"))
		req.RemoteAddr = "10.0.0.2:4000"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	got := 0
	for i := 0; i < 250 && got != http.StatusTooManyRequests; i++ {
		got = send("198.51.100.7")
	}
	if got != http.StatusTooManyRequests {
		t.Fatalf("250 requests of one client: last status %d, want 429", got)
	}
	if got := send("198.51.100.8"); got != http.StatusBadRequest {
		t.Errorf("another client behind the same proxy: status %d, want 400", got)
	}
}
