package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// runClock is the server's clock in these tests. While the fixtures are
// built it stands still at lagP0, and each fixture request carries lagP0
// bound on its context, which the request keeps, so every fixture write is
// at lagP0. Once stepping, the clock moves a second on every read it answers itself
// and counts those reads, so a request that reads it twice stamps two
// instants.
type runClock struct {
	mu    sync.Mutex
	at    time.Time
	step  bool
	reads int
}

func (c *runClock) Now(ctx context.Context) time.Time {
	if at, ok := clock.EffectiveNow(ctx); ok {
		return at
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.step {
		c.reads++
		c.at = c.at.Add(time.Second)
	}
	return c.at
}

// stepFrom starts stepping from at, with no reads counted yet.
func (c *runClock) stepFrom(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.step, c.reads = at, true, 0
}

func (c *runClock) count() (time.Time, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at, c.reads
}

// instantRig is a server on a runClock, in one mode, with a monthly plan
// that prices calls at 1c, whose subscriptions start on lagP0 and end their
// first period on lagB (both from close_lag_e2e_test.go: April 1 and May 1,
// 2026). No invoice grace: a period is due once it has ended.
type instantRig struct {
	t        *testing.T
	db       *postgres.DB
	clk      *runClock
	srv      *Server
	auth     string
	tenantID string
	live     bool
	planID   string
}

func newInstantRig(t *testing.T, live bool) *instantRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	clk := &runClock{at: lagP0}
	r := &instantRig{t: t, db: db, clk: clk, srv: NewServer(db, clk, nil, WithInvoiceGrace(0)), live: live}
	r.tenantID = testutil.CreateTestTenant(t, db, "request one instant")
	r.auth = "Bearer " + createAPIKeyWithMode(t, db, r.tenantID, live)
	meter := r.must(http.MethodPost, "/v1/meters", lagP0, map[string]any{
		"event_name": "instant_calls", "name": "Calls", "unit": "calls",
	}, http.StatusCreated)
	plan := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
		"code": "one-instant", "name": "One instant", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meter["id"], "unit_amount_cents": "1"}},
	}, http.StatusCreated)
	r.planID = plan["id"].(string)
	return r
}

// subscribe creates a customer on the plan, starting on lagP0, with 10 calls
// in its first period, so the period's close makes an invoice. It returns the
// subscription's id and the customer's.
func (r *instantRig) subscribe(name string) (subID, custID string) {
	r.t.Helper()
	cust := r.must(http.MethodPost, "/v1/customers", lagP0, map[string]any{
		"external_id": "cus_" + name, "display_name": name, "email": name + "@example.test",
	}, http.StatusCreated)
	r.must(http.MethodPost, "/v1/customers/"+cust["id"].(string)+"/plan", lagP0, map[string]any{"plan_id": r.planID}, http.StatusOK)
	sub := flowList(r.must(http.MethodGet, "/v1/subscriptions?customer_id="+cust["id"].(string)+"&status=active", lagP0, nil, http.StatusOK), "data")[0]
	used := lagP0.AddDate(0, 0, 1)
	r.must(http.MethodPost, "/v1/usage-events", used, map[string]any{
		"external_customer_id": "cus_" + name, "event_name": "instant_calls", "quantity": 10,
		"timestamp": used.Format(time.RFC3339), "idempotency_key": "use-" + name,
	}, http.StatusCreated)
	return sub["id"].(string), cust["id"].(string)
}

// do serves one request. A non-zero at binds that instant on the request, as
// the fixtures do; the zero time leaves it to the server to bind the
// request's time.
func (r *instantRig) do(method, path string, at time.Time, body any) (int, []byte) {
	r.t.Helper()
	ctx := context.Background()
	if !at.IsZero() {
		ctx = clock.WithEffectiveNow(ctx, at)
	}
	return serveJSON(r.srv, r.auth, method, path, ctx, body)
}

func (r *instantRig) must(method, path string, at time.Time, body any, want int) map[string]any {
	r.t.Helper()
	code, raw := r.do(method, path, at, body)
	if code != want {
		r.t.Fatalf("%s %s: %d %s, want %d", method, path, code, raw, want)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// subsUpdated returns each subscription's updated_at, which the period close
// stamps from the context's clock.
func (r *instantRig) subsUpdated(ids ...string) []time.Time {
	r.t.Helper()
	tx, err := r.db.BeginTx(postgres.WithLivemode(context.Background(), r.live), postgres.TxTenant, r.tenantID)
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	out := make([]time.Time, len(ids))
	for i, id := range ids {
		if err := tx.QueryRow(`SELECT updated_at FROM subscriptions WHERE id = $1`, id).Scan(&out[i]); err != nil {
			r.t.Fatalf("read subscription %s: %v", id, err)
		}
		out[i] = out[i].UTC()
	}
	return out
}

// cycleInvoices returns the created_at and issued_at of the tenant's
// cycle invoices, one pair per invoice.
func (r *instantRig) cycleInvoices() [][2]*time.Time {
	r.t.Helper()
	tx, err := r.db.BeginTx(postgres.WithLivemode(context.Background(), r.live), postgres.TxTenant, r.tenantID)
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.Query(`SELECT created_at, issued_at FROM invoices WHERE billing_reason = 'subscription_cycle' ORDER BY id`)
	if err != nil {
		r.t.Fatalf("read invoices: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out [][2]*time.Time
	for rows.Next() {
		var created time.Time
		var issued *time.Time
		if err := rows.Scan(&created, &issued); err != nil {
			r.t.Fatalf("scan: %v", err)
		}
		c := created.UTC()
		out = append(out, [2]*time.Time{&c, issued})
	}
	return out
}

// The manual billing run is a job that a request starts, so it runs as the
// scheduled run does: its handler drops the request's instant, and each
// subscription is billed on its own instant, none of them the request's.
// Four reads of the server's clock: the request's, the run's due cutoff,
// then one per subscription. The invoices are dated at their period's
// boundary. In both modes.
func TestBillingRun_EachSubscriptionIsBilledOnItsOwnTime(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(map[bool]string{false: "test mode", true: "live"}[live], func(t *testing.T) {
			r := newInstantRig(t, live)
			a, _ := r.subscribe("run_a")
			b, _ := r.subscribe("run_b")
			start := lagB.Add(time.Hour)
			r.clk.stepFrom(start)
			r.must(http.MethodPost, "/v1/billing/run", time.Time{}, nil, http.StatusOK)
			_, reads := r.clk.count()
			up := r.subsUpdated(a, b)
			rows := map[time.Time]bool{start.Add(3 * time.Second): true, start.Add(4 * time.Second): true}
			if reads != 4 || up[0].Equal(up[1]) || !rows[up[0]] || !rows[up[1]] {
				t.Errorf("%d server reads; closed periods updated %v and %v; want 4 reads (request, cutoff, one per row), each row at its own read (%v)",
					reads, up[0], up[1], rows)
			}
			invs := r.cycleInvoices()
			if len(invs) != 2 {
				t.Fatalf("%d cycle invoices, want one per subscription", len(invs))
			}
			for i, inv := range invs {
				if !inv[0].Equal(lagB) || inv[1] == nil || !inv[1].UTC().Equal(lagB) {
					t.Errorf("invoice %d created %v, issued %v; want both at the period's boundary %v", i, inv[0], inv[1], lagB)
				}
			}
		})
	}
}

// A cancel closes an ended period first, then cancels in the new one. A
// subscription's route runs on one instant, and the close and the cancel both
// read it: one read of the server's clock, in both modes. The ended period's
// invoice is dated at its boundary.
func TestCancel_TheCloseAndTheCancelShareOneInstant(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(map[bool]string{false: "test mode", true: "live"}[live], func(t *testing.T) {
			r := newInstantRig(t, live)
			_, cust := r.subscribe("cxl")
			r.clk.stepFrom(lagB.Add(time.Hour))
			r.must(http.MethodDelete, "/v1/customers/"+cust+"/plan", time.Time{}, nil, http.StatusOK)
			_, reads := r.clk.count()
			invs := r.cycleInvoices()
			if reads != 1 || len(invs) != 1 || !invs[0][0].Equal(lagB) {
				t.Errorf("%d server reads, closing invoices %v; want one read and the ended period's invoice at its boundary %v", reads, invs, lagB)
			}
		})
	}
}

// Finalize collects right after it finalizes. An invoice's route runs on one
// instant, and the finalize and the settle both read it, so an invoice that
// credits cover is issued and paid at that one time: one read of the
// server's clock, in both modes.
func TestFinalize_ACreditCoveredInvoiceIsIssuedAndPaidAtOneInstant(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(map[bool]string{false: "test mode", true: "live"}[live], func(t *testing.T) {
			r := newInstantRig(t, live)
			cust := r.must(http.MethodPost, "/v1/customers", lagP0, map[string]any{
				"external_id": "cus_fin", "display_name": "Fin", "email": "fin@example.test",
			}, http.StatusCreated)
			r.must(http.MethodPost, "/v1/credits/grant", lagP0, map[string]any{
				"customer_id": cust["id"], "currency": "USD", "amount_cents": 3000, "description": "covers the invoice",
			}, http.StatusCreated)
			inv := r.must(http.MethodPost, "/v1/invoices", lagP0, map[string]any{
				"customer_id": cust["id"], "currency": "USD",
				"line_items": []map[string]any{{"description": "one-off", "quantity": 1, "unit_amount_cents": 3000}},
			}, http.StatusCreated)
			id := inv["id"].(string)
			start := lagP0.Add(time.Hour)
			r.clk.stepFrom(start)
			r.must(http.MethodPost, "/v1/invoices/"+id+"/finalize", time.Time{}, nil, http.StatusOK)
			_, reads := r.clk.count()
			want := start.Add(time.Second) // the request's read
			got := r.must(http.MethodGet, "/v1/invoices/"+id, lagP0, nil, http.StatusOK)
			issued, _ := time.Parse(time.RFC3339Nano, flowStr(got, "invoice", "issued_at"))
			paid, _ := time.Parse(time.RFC3339Nano, flowStr(got, "invoice", "paid_at"))
			if reads != 1 || flowStr(got, "invoice", "status") != "paid" || !issued.Equal(want) || !paid.Equal(want) {
				t.Errorf("%d server reads; status %v, issued %v, paid %v; want one read, paid, both at %v",
					reads, flowStr(got, "invoice", "status"), issued, paid, want)
			}
		})
	}
}
