package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Each of these requests reads or checks something inside its transaction. As
// many at once as the pool has connections all finish: the read is on the
// transaction's own connection. If each asked for a second one, none would get
// it before its time limit.
func TestE2E_PoolConnections_AsManyRequestsAtOnceAsConnections(t *testing.T) {
	const requests = 4
	for _, tc := range []struct {
		name string
		// prepare makes what request i needs and returns the request, its
		// answer's status, and the customer whose rules lock it waits for.
		prepare func(r *poolRig, i int) (method, path string, body any, want int, customerID string)
	}{
		{"schedule a plan change", func(r *poolRig, i int) (string, string, any, int, string) {
			cust := r.customer(i)
			sub := r.subscribe(cust, i)
			return http.MethodPost, "/v1/subscriptions/" + sub + "/schedule-plan-change", map[string]any{"plan_id": r.planB}, 200, cust
		}},
		{"create a subscription", func(r *poolRig, i int) (string, string, any, int, string) {
			cust := r.customer(i)
			return http.MethodPost, "/v1/subscriptions", map[string]any{
				"code": fmt.Sprintf("pool-%d", i), "display_name": "Pool", "customer_id": cust, "plan_id": r.planA, "billing_time": "calendar",
			}, 201, cust
		}},
		{"archive a customer", func(r *poolRig, i int) (string, string, any, int, string) {
			cust := r.customer(i)
			return http.MethodPatch, "/v1/customers/" + cust, map[string]any{"status": "archived"}, 200, cust
		}},
		{"save a billing profile", func(r *poolRig, i int) (string, string, any, int, string) {
			cust := r.customer(i)
			return http.MethodPut, "/v1/customers/" + cust + "/billing-profile", map[string]any{"legal_name": "Pool", "currency": "USD"}, 200, cust
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPoolRig(t)
			admin := testutil.AdminPool(t)
			held, err := admin.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = held.Rollback() })
			type answer struct {
				code int
				raw  []byte
			}
			answers := make(chan answer, requests)
			var send []func()
			want := 0
			for i := range requests {
				method, path, body, status, cust := tc.prepare(r, i)
				want = status
				if err := postgres.LockCustomerRulesTx(context.Background(), held, r.tenantID, cust); err != nil {
					t.Fatal(err)
				}
				send = append(send, func() {
					code, raw := serveJSON(r.srv, r.auth, method, path, context.Background(), body)
					answers <- answer{code, raw}
				})
			}
			r.capPool(requests)
			for _, f := range send {
				r.running.Go(f)
			}
			testutil.WaitForLockWaiters(t, context.Background(), admin, "pg_advisory_xact_lock", requests)
			_ = held.Rollback()
			for i := range requests {
				select {
				case a := <-answers:
					if a.code != want {
						t.Errorf("answered %d %s, want %d", a.code, a.raw, want)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("%d of %d requests answered in 10 s", i, requests)
				}
			}
		})
	}
}

// The same for installing a recipe, one in each account.
func TestE2E_PoolConnections_AsManyInstallsAtOnceAsConnections(t *testing.T) {
	const installs = 4
	db := testutil.SetupTestDB(t)
	admin := testutil.AdminPool(t)
	r := startPoolRig(t, db)
	var tenants []string
	var auths []string
	for i := range installs {
		tenantID := testutil.CreateTestTenant(t, db, fmt.Sprintf("Pool Recipe %d", i))
		tenants = append(tenants, tenantID)
		auths = append(auths, "Bearer "+createAPIKeyWithMode(t, db, tenantID, false))
	}
	held := hold(t, admin, `SELECT 1 FROM tenants WHERE id = ANY($1) FOR UPDATE`, tenants)
	r.capPool(installs)
	codes := make(chan int, installs)
	for _, auth := range auths {
		r.running.Go(func() {
			code, _ := serveJSON(r.srv, auth, http.MethodPost, "/v1/recipes/openai_style/instantiate", context.Background(), map[string]any{})
			codes <- code
		})
	}
	testutil.WaitForLockWaiters(t, context.Background(), admin, "INSERT INTO meters", installs)
	held.release()
	for i := range installs {
		select {
		case code := <-codes:
			if code != http.StatusCreated {
				t.Errorf("install answered %d, want 201", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of %d installs answered in 10 s", i, installs)
		}
	}
}

// Issuing one credit note many times at once, with fewer connections than
// requests: one issues it, the others answer, and none waits for the pool with
// the invoice locked.
func TestE2E_PoolConnections_OneCreditNoteIssuedManyTimesAtOnce(t *testing.T) {
	const issues, connections = 6, 3
	r := newPoolRig(t)
	admin := testutil.AdminPool(t)
	inv := flowStr(r.call(http.MethodPost, "/v1/invoices", map[string]any{
		"customer_id": r.customer(0), "line_items": []map[string]any{{"description": "Work", "quantity": 1, "unit_amount_cents": 5000}},
	}, 201), "id")
	r.call(http.MethodPost, "/v1/invoices/"+inv+"/finalize", nil, 200)
	note := flowStr(r.call(http.MethodPost, "/v1/credit-notes", map[string]any{
		"invoice_id": inv, "reason": "goodwill", "lines": []map[string]any{{"description": "Off", "quantity": 1, "unit_amount_cents": 1000}},
	}, 201), "id")
	held := hold(t, admin, `SELECT 1 FROM invoices WHERE id = $1 FOR UPDATE`, inv)
	r.capPool(connections)
	codes := make(chan int, issues)
	for range issues {
		r.running.Go(func() {
			code, _ := serveJSON(r.srv, r.auth, http.MethodPost, "/v1/credit-notes/"+note+"/issue", context.Background(), map[string]any{})
			codes <- code
		})
	}
	testutil.WaitForLockWaiters(t, context.Background(), admin, "", connections)
	held.release()
	for i := range issues {
		select {
		case code := <-codes:
			if code != http.StatusOK && code != http.StatusConflict {
				t.Errorf("issue answered %d, want 200 or 409", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of %d issues answered in 10 s", i, issues)
		}
	}
}

type poolRig struct {
	t            *testing.T
	db           *postgres.DB
	srv          *Server
	auth         string
	tenantID     string
	planA, planB string
	running      sync.WaitGroup // the requests still running
}

func startPoolRig(t *testing.T, db *postgres.DB) *poolRig {
	t.Helper()
	r := &poolRig{t: t, db: db, srv: NewServer(db, clock.Real(), nil)}
	// Last of the cleanups, when the locks are released and the pool's limit
	// is lifted: no request runs into the next test.
	t.Cleanup(r.running.Wait)
	return r
}

func newPoolRig(t *testing.T) *poolRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	r := startPoolRig(t, db)
	r.tenantID = testutil.CreateTestTenant(t, db, "Pool Connections Co")
	r.auth = "Bearer " + createAPIKeyWithMode(t, db, r.tenantID, false)
	r.planA, r.planB = r.plan("pool-a"), r.plan("pool-b")
	return r
}

func (r *poolRig) call(method, path string, body any, want int) map[string]any {
	r.t.Helper()
	code, raw := serveJSON(r.srv, r.auth, method, path, context.Background(), body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || code != want {
		r.t.Fatalf("%s %s: %d %s, want %d", method, path, code, raw, want)
	}
	return out
}

func (r *poolRig) plan(code string) string {
	r.t.Helper()
	return flowStr(r.call(http.MethodPost, "/v1/plans", map[string]any{
		"code": code, "name": code, "currency": "USD", "billing_interval": "monthly",
		"base_amount_cents": 1000, "base_bill_timing": "in_arrears", "prices": []map[string]any{},
	}, 201), "id")
}

func (r *poolRig) customer(i int) string {
	r.t.Helper()
	return flowStr(r.call(http.MethodPost, "/v1/customers", map[string]any{
		"external_id": fmt.Sprintf("pool-%d", i), "display_name": "Pool", "email": fmt.Sprintf("pool%d@example.test", i),
	}, 201), "id")
}

func (r *poolRig) subscribe(customerID string, i int) string {
	r.t.Helper()
	return flowStr(r.call(http.MethodPost, "/v1/subscriptions", map[string]any{
		"code": fmt.Sprintf("pool-sub-%d", i), "display_name": "Pool", "customer_id": customerID, "plan_id": r.planA, "billing_time": "calendar",
	}, 201), "id")
}

// capPool limits the pool to n connections. When the test ends it lifts the
// limit and hands a connection to each waiter, so none stays behind.
func (r *poolRig) capPool(n int) {
	r.db.Pool.SetMaxOpenConns(n)
	r.t.Cleanup(func() {
		r.db.Pool.SetMaxOpenConns(0)
		for range n {
			_ = r.db.Pool.Ping()
		}
	})
}
