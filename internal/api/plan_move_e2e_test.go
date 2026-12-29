package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// activeSubID is the rig customer's active subscription, "" when none.
func (r *lagRig) activeSubID() string {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.t.Context(), postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var id string
	err = tx.QueryRowContext(r.t.Context(), `SELECT id FROM subscriptions WHERE customer_id = $1 AND status = 'active'`, r.custID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		r.t.Fatalf("read the active subscription: %v", err)
	}
	return id
}

// liveUnbilled is the live balance's unbilled usage in USD at the instant at.
func (r *lagRig) liveUnbilled(at time.Time) int64 {
	r.t.Helper()
	var n int64
	for _, b := range flowList(r.must(http.MethodGet, "/v1/credits/balance/"+r.custID+"/live", at, nil, http.StatusOK), "balances") {
		if flowStr(b, "currency") == "USD" {
			n += flowInt(b, "unbilled_usage_cents")
		}
	}
	return n
}

// finalInvoice is the subscription's one final invoice.
func (r *lagRig) finalInvoice(subID string) lagInvoice {
	r.t.Helper()
	invs := r.invoicesOf(subID)
	if len(invs) != 1 || invs[0].reason != string(domain.BillingReasonSubscriptionCancel) {
		r.logInvoices(invs)
		r.t.Fatalf("%d invoices on %s, want its final invoice only", len(invs), subID)
	}
	return invs[0]
}

// A customer moved mid-month: the usage before the move is billed on the old
// plan's final invoice at its prices, and the usage after it on the new
// plan's first close at the new prices, morning included in neither twice.
// The live balance's unbilled figure agrees with each invoice before it is
// written.
func TestE2E_PlanMove_MidMonth(t *testing.T) {
	r := newLagRigBare(t, 100_000)
	pricier := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
		"code": "plan_3c", "name": "Three cents", "currency": "USD",
		"prices": []map[string]any{{"meter_id": r.meterID, "unit_amount_cents": "3"}},
	}, http.StatusCreated)["id"].(string)

	set := r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", lagP0, map[string]any{"plan_id": r.planA}, http.StatusOK)
	if set["plan_id"] != r.planA || set["final_invoice_id"] != nil {
		t.Fatalf("plan set on a customer with none: %v, want plan A and no final invoice", set)
	}
	old := r.activeSubID()

	r.ingest(lagP0.AddDate(0, 0, 4), 100)
	r.ingest(dayAt(9, 0), 10) // the move day's morning, before the move
	if got := r.liveUnbilled(dayAt(13, 0)); got != 110 {
		t.Fatalf("live unbilled before the move = %dc, want 110c at plan A's 1c", got)
	}

	moved := r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", dayAt(14, 0), map[string]any{"plan_id": pricier}, http.StatusOK)
	final := r.finalInvoice(old)
	if moved["plan_id"] != pricier || moved["final_invoice_id"] != final.id {
		t.Fatalf("move answered %v, want the new plan and final invoice %s", moved, final.id)
	}
	if final.sum("usage") != 110 || final.status != "paid" {
		t.Fatalf("final invoice: %dc usage, %s; want 110c, paid from credit", final.sum("usage"), final.status)
	}
	if got := r.liveUnbilled(dayAt(14, 30)); got != 0 {
		t.Fatalf("live unbilled just after the move = %dc, want 0: the morning is on the final invoice", got)
	}

	r.subID = r.activeSubID()
	if s := r.sub(); s.PlanID != pricier || !s.CurrentBillingPeriodStart.Equal(uwDay) || !s.StartedAt.Equal(dayAt(14, 0)) {
		t.Fatalf("new record: plan %s, period start %v, started %v; want the new plan from %v, started at the move", s.PlanID, s.CurrentBillingPeriodStart, s.StartedAt, uwDay)
	}
	r.ingest(dayAt(15, 0), 20)
	r.ingest(uwDay.AddDate(0, 0, 10), 30)
	if got := r.liveUnbilled(uwDay.AddDate(0, 0, 15)); got != 150 {
		t.Fatalf("live unbilled after the move = %dc, want 150c: 50 calls at 3c", got)
	}
	if got := r.closePeriod(uwDay).sum("usage"); got != 150 {
		t.Fatalf("new plan's close: %dc usage, want 150c", got)
	}
	if n := len(r.invoicesOf(old)); n != 1 {
		t.Fatalf("%d invoices on the old record after the close, want its final invoice only", n)
	}
	wantUsageBilledOnce(t)
}

// A move to the plan the customer has changes nothing, and each refusal
// leaves the customer's record and invoices as they were.
func TestE2E_PlanMove_LeftAsItIsOrRefused(t *testing.T) {
	r := newLagRigBare(t, 0)
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", lagP0, map[string]any{"plan_id": r.planA}, http.StatusOK)
	sub := r.activeSubID()
	euro := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
		"code": "plan_eur", "name": "Euro", "currency": "EUR", "prices": []map[string]any{},
	}, http.StatusCreated)["id"].(string)
	r.must(http.MethodPut, "/v1/customers/"+r.custID+"/billing-profile", lagP0, map[string]any{"currency": "USD"}, http.StatusOK)
	r.must(http.MethodPatch, "/v1/plans/"+r.planC, lagP0, map[string]any{"status": "archived"}, http.StatusOK)
	at := lagP0.AddDate(0, 0, 5)

	// The same plan changes nothing, archived or not.
	for _, status := range []string{"active", "archived"} {
		if status == "archived" {
			r.must(http.MethodPatch, "/v1/plans/"+r.planA, lagP0, map[string]any{"status": "archived"}, http.StatusOK)
		}
		same := r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", at, map[string]any{"plan_id": r.planA}, http.StatusOK)
		if same["final_invoice_id"] != nil || r.activeSubID() != sub {
			t.Fatalf("move to the same %s plan: %v, active %s; want no final invoice and %s still active", status, same, r.activeSubID(), sub)
		}
	}
	for _, c := range []struct {
		name, customer string
		body           map[string]any
		status         int
		code, msg      string
	}{
		{"no plan_id", r.custID, map[string]any{}, http.StatusUnprocessableEntity, "validation_error", "plan_id"},
		{"unknown plan", r.custID, map[string]any{"plan_id": "hc_pln_missing"}, http.StatusUnprocessableEntity, "validation_error", "not found"},
		{"archived plan", r.custID, map[string]any{"plan_id": r.planC}, http.StatusConflict, "invalid_state", "archived"},
		{"other currency", r.custID, map[string]any{"plan_id": euro}, http.StatusConflict, "invalid_state", "billing profile is set to USD"},
		{"unknown customer", "hc_cus_missing", map[string]any{"plan_id": r.planB}, http.StatusNotFound, "not_found", "customer"},
	} {
		code, raw := r.do(http.MethodPost, "/v1/customers/"+c.customer+"/plan", at, c.body)
		wantAPIError(t, code, raw, c.status, c.code, c.msg)
		if r.activeSubID() != sub || len(r.invoicesOf(sub)) != 0 {
			t.Fatalf("%s: the refusal changed the customer's record or wrote an invoice", c.name)
		}
	}

	r.must(http.MethodPatch, "/v1/customers/"+r.custID, at, map[string]any{"status": "archived"}, http.StatusOK)
	code, raw := r.do(http.MethodPost, "/v1/customers/"+r.custID+"/plan", at, map[string]any{"plan_id": r.planB})
	wantAPIError(t, code, raw, http.StatusConflict, "invalid_state", "customer is archived")
	if got := r.activeSubID(); got != "" {
		t.Fatalf("archived customer has active record %s after the refused move", got)
	}
}

// DELETE ends the plan and answers its final invoice. On a customer with no
// plan it changes nothing.
func TestE2E_EndPlan(t *testing.T) {
	r := newLagRigGranted(t, 100_000)
	r.ingest(lagP0.AddDate(0, 0, 4), 100)

	ended := r.must(http.MethodDelete, "/v1/customers/"+r.custID+"/plan", uwDay, nil, http.StatusOK)
	final := r.finalInvoice(r.subID)
	if ended["final_invoice_id"] != final.id || ended["plan_id"] != nil || ended["status"] != "active" {
		t.Fatalf("end answered %v, want an active customer with no plan and final invoice %s", ended, final.id)
	}
	if final.sum("usage") != 100 || final.status != "paid" || r.activeSubID() != "" {
		t.Fatalf("final invoice %dc usage, %s; active record %q; want 100c paid and none", final.sum("usage"), final.status, r.activeSubID())
	}

	again := r.must(http.MethodDelete, "/v1/customers/"+r.custID+"/plan", uwDay.AddDate(0, 0, 1), nil, http.StatusOK)
	if again["final_invoice_id"] != nil || len(r.invoicesOf(r.subID)) != 1 {
		t.Fatalf("end with no plan answered %v, want no final invoice and nothing written", again)
	}
}

// Archiving ends the plan and bills the usage so far (ADR-067, amended
// 2026-12-08). Unarchiving gives no plan back.
func TestE2E_Archive_EndsThePlan(t *testing.T) {
	r := newLagRigGranted(t, 100_000)
	r.ingest(lagP0.AddDate(0, 0, 4), 100)

	// An archive refused after it ended the plan, on its transaction (a new
	// email on the CC list is checked against the locked row), leaves it.
	r.must(http.MethodPatch, "/v1/customers/"+r.custID, uwDay, map[string]any{"additional_emails": []string{"cc@example.test"}}, http.StatusOK)
	code, raw := r.do(http.MethodPatch, "/v1/customers/"+r.custID, uwDay, map[string]any{"status": "archived", "email": "cc@example.test"})
	wantAPIError(t, code, raw, http.StatusUnprocessableEntity, "validation_error", "additional-emails list")
	if r.activeSubID() != r.subID || len(r.invoicesOf(r.subID)) != 0 {
		t.Fatal("the refused archive ended the plan or billed it")
	}

	r.must(http.MethodPatch, "/v1/customers/"+r.custID, uwDay, map[string]any{"status": "archived"}, http.StatusOK)
	if final := r.finalInvoice(r.subID); final.sum("usage") != 100 || final.status != "paid" || r.activeSubID() != "" {
		t.Fatalf("after the archive: final invoice %dc usage, %s; active record %q; want 100c paid and none", final.sum("usage"), final.status, r.activeSubID())
	}
	back := r.must(http.MethodPatch, "/v1/customers/"+r.custID, uwDay.AddDate(0, 0, 1), map[string]any{"status": "active"}, http.StatusOK)
	if back["plan_id"] != nil || r.activeSubID() != "" {
		t.Fatalf("unarchived customer %v, active record %q; want no plan", back, r.activeSubID())
	}
}

// holdNumberRow takes the account's invoice-number row on the admin pool and
// returns the open transaction. A final invoice and a period close each take
// that row after their subscription row, so each waits there holding it.
func holdNumberRow(t *testing.T, ctx context.Context, admin *sql.DB, tenantID string) *sql.Tx {
	t.Helper()
	hold, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin number-row hold: %v", err)
	}
	t.Cleanup(func() { _ = hold.Rollback() }) // released by the test already, or on a failure
	if _, err := hold.ExecContext(ctx, `
		INSERT INTO tenant_settings (tenant_id) VALUES ($1)
		ON CONFLICT (tenant_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id`, tenantID); err != nil {
		t.Fatalf("hold the invoice-number row: %v", err)
	}
	return hold
}

// holdCustomerRulesLock takes the customer's customer-rules lock on the admin
// pool and returns the open transaction.
func holdCustomerRulesLock(t *testing.T, ctx context.Context, admin *sql.DB, r *lagRig) *sql.Tx {
	t.Helper()
	hold, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lock hold: %v", err)
	}
	t.Cleanup(func() { _ = hold.Rollback() }) // released by the test already, or on a failure
	if _, err := hold.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"customer_rules:"+r.tenantID+":"+r.custID); err != nil {
		t.Fatalf("hold the customer-rules lock: %v", err)
	}
	return hold
}

// TestE2E_PlanEndRacesPeriodClose: an archive or a move at 23:00 on the
// period's last day, and the billing run closing that period at 01:00, at
// once. Each ends the plan under the customer-rules lock, then takes the
// subscription row, then the number row; the close takes the subscription
// row, then the number row, and never the customer-rules lock. So neither
// waits for a lock the other holds while it waits for one of its own: no
// deadlock, whichever goes first.
func TestE2E_PlanEndRacesPeriodClose(t *testing.T) {
	changeAt, runAt := lagB.Add(-time.Hour), lagB.Add(time.Hour)
	for _, c := range []struct {
		name, method string
		path         func(r *lagRig) string
		body         func(r *lagRig) any
		// done checks the change went through when it went first.
		done func(t *testing.T, r *lagRig)
	}{
		{
			name: "archive", method: http.MethodPatch,
			path: func(r *lagRig) string { return "/v1/customers/" + r.custID },
			body: func(*lagRig) any { return map[string]any{"status": "archived"} },
			done: func(t *testing.T, r *lagRig) {
				if got := r.customerField(r.custID, "status"); got != "archived" || r.activeSubID() != "" {
					t.Fatalf("customer %v, active record %q; want archived with none", got, r.activeSubID())
				}
			},
		},
		{
			name: "move", method: http.MethodPost,
			path: func(r *lagRig) string { return "/v1/customers/" + r.custID + "/plan" },
			body: func(r *lagRig) any { return map[string]any{"plan_id": r.planB} },
			done: func(t *testing.T, r *lagRig) {
				if got := r.customerField(r.custID, "plan_id"); got != r.planB {
					t.Fatalf("customer on %v, want plan B", got)
				}
			},
		},
	} {
		// The close holds the subscription row while it waits at the number
		// row; the change, holding the customer-rules lock, waits at the
		// subscription row. Once the close commits, the change finds the
		// period moved, prices again and finds a period that starts after
		// its instant, as a cancel does: 409 concurrent_change in its own
		// words, not a broken deadlock's, and the customer keeps the plan.
		//
		// Mutation-verify: read the customer FOR UPDATE in the customer
		// store's WithCustomerRulesLock → the close's invoice insert waits on
		// that row for its foreign key, Postgres breaks the deadlock, and the
		// archive answers the deadlock's 409, not its own.
		t.Run(c.name+"/close_first", func(t *testing.T) {
			r := newLagRigGranted(t, 100_000)
			r.ingest(lagP0.AddDate(0, 0, 4), 100)
			ctx, admin := t.Context(), testutil.AdminPool(t)

			hold := holdNumberRow(t, ctx, admin, r.tenantID)
			run := r.start(http.MethodPost, "/v1/billing/run", runAt, nil)
			testutil.WaitForLockWaitersOrDone(t, ctx, admin, "INSERT INTO tenant_settings", 1, run.done)
			change := r.start(c.method, c.path(r), changeAt, c.body(r))
			testutil.WaitForLockWaitersOrDone(t, ctx, admin, "UPDATE subscriptions", 1, change.done)
			release(t, hold)

			codeR, rawR := run.wait(t, "the billing run")
			codeC, rawC := change.wait(t, "the "+c.name)
			var ran struct {
				Invoices int `json:"invoices_generated"`
			}
			_ = json.Unmarshal(rawR, &ran) // a body that is not the run's leaves 0, which the check reports
			if codeR != http.StatusOK || ran.Invoices != 1 {
				t.Fatalf("the run = %d %s, want 200 with 1 invoice", codeR, rawR)
			}
			wantAPIError(t, codeC, rawC, http.StatusConflict, "concurrent_change", "plan changed")
			if got := r.customerField(r.custID, "status"); got != "active" || r.activeSubID() != r.subID {
				t.Fatalf("customer %v, active record %q; want active on %s", got, r.activeSubID(), r.subID)
			}
			if got := r.cycleInvoice(r.invoices(), lagP0).sum("usage"); got != 100 || len(r.invoices()) != 1 {
				t.Fatalf("April's close %dc usage, %d invoices; want 100c and no final invoice", got, len(r.invoices()))
			}
		})

		// The change holds the subscription row while it waits at the number
		// row. The run skips a locked subscription (GetDueBillingForTenant
		// reads FOR UPDATE SKIP LOCKED), so it waits for nothing and bills
		// nothing; the change's final invoice bills April, and the ended
		// record has no close.
		t.Run(c.name+"/change_first", func(t *testing.T) {
			r := newLagRigGranted(t, 100_000)
			r.ingest(lagP0.AddDate(0, 0, 4), 100)
			ctx, admin := t.Context(), testutil.AdminPool(t)

			hold := holdNumberRow(t, ctx, admin, r.tenantID)
			change := r.start(c.method, c.path(r), changeAt, c.body(r))
			testutil.WaitForLockWaitersOrDone(t, ctx, admin, "INSERT INTO tenant_settings", 1, change.done)
			if n := r.run(runAt); n != 0 {
				t.Fatalf("the run billed %d invoices while the %s held the subscription, want 0", n, c.name)
			}
			release(t, hold)

			if code, raw := change.wait(t, "the "+c.name); code != http.StatusOK {
				t.Fatalf("the %s = %d %s, want 200", c.name, code, raw)
			}
			c.done(t, r)
			if final := r.finalInvoice(r.subID); final.sum("usage") != 100 {
				t.Fatalf("final invoice %dc usage, want 100c", final.sum("usage"))
			}
			wantUsageBilledOnce(t)
		})
	}
}

// A request bound to an instant before a move that committed first finds a
// record newer than itself. Priced at its instant, that record's final
// invoice would bill again the morning its predecessor's billed, so a move,
// an end and an archive each answer 409 concurrent_change and change nothing.
//
// Mutation-verify: drop the StartedAt check in pricePlanEnd → the move answers
// 200 and the morning is billed twice.
func TestE2E_PlanChange_RecordNewerThanTheRequest(t *testing.T) {
	r := newLagRigBare(t, 100_000)
	plan := "/v1/customers/" + r.custID + "/plan"
	r.must(http.MethodPost, plan, lagP0, map[string]any{"plan_id": r.planA}, http.StatusOK)
	r.ingest(dayAt(9, 0), 10)
	r.must(http.MethodPost, plan, dayAt(14, 1), map[string]any{"plan_id": r.planB}, http.StatusOK)
	newer := r.activeSubID()

	for _, c := range []struct {
		name, method, path string
		body               any
	}{
		{"move", http.MethodPost, plan, map[string]any{"plan_id": r.planC}},
		{"end", http.MethodDelete, plan, nil},
		{"archive", http.MethodPatch, "/v1/customers/" + r.custID, map[string]any{"status": "archived"}},
	} {
		code, raw := r.do(c.method, c.path, dayAt(14, 0), c.body)
		wantAPIError(t, code, raw, http.StatusConflict, "concurrent_change", "plan changed")
		if r.activeSubID() != newer || len(r.invoicesOf(newer)) != 0 {
			t.Fatalf("%s: the refused change ended %s or billed it", c.name, newer)
		}
	}
	wantUsageBilledOnce(t)
}

// A move that arrived just before the month's end, served after an end that
// arrived just after it. The end bills the month, the last day included, and
// ends the plan after the move's instant. A record the move made at its
// instant would start before that end, with its first period the month's
// last day: its close would bill that day again. So the move answers 409
// concurrent_change and makes nothing; sent again, it goes through.
//
// Mutation-verify: drop refuseStartBeforeEndTx → the move answers 200 and
// the doctor finds Apr 30's usage on both April invoices.
func TestE2E_PlanMove_AfterAnEndThatArrivedLater(t *testing.T) {
	r := newLagRig(t) // on plan A from Apr 1
	r.ingest(lagB.Add(-12*time.Hour), 10)
	moveAt, endAt := lagB.Add(-100*time.Millisecond), lagB.Add(100*time.Millisecond)
	ended := r.subID
	r.cancelNow(endAt)
	code, raw := r.do(http.MethodPost, "/v1/customers/"+r.custID+"/plan", moveAt, map[string]any{"plan_id": r.planB})
	if made := r.activeSubID(); made != "" {
		r.run(lagB.Add(time.Hour)) // closes the made record's first period
		r.logInvoices(r.invoicesOf(ended))
		r.logInvoices(r.invoicesOf(made))
	}
	wantUsageBilledOnce(t)
	wantAPIError(t, code, raw, http.StatusConflict, "concurrent_change", "ended at 2026-05-01T00:00:00.1Z, after this request arrived")

	r.setPlan(endAt.Add(time.Second), r.planB)
	if s := r.sub(); !s.CurrentBillingPeriodStart.Equal(lagB) {
		t.Fatalf("the move sent again starts its period at %v, want %v", s.CurrentBillingPeriodStart, lagB)
	}
}

// A plan set that commits between a move's pricing and its lock: the move
// finds a record it did not price, prices again with it, then moves the
// customer.
//
// Mutation-verify: drop checkPlanNotMovedTx from movePlanOnce, or try once in MovePlan →
// the move answers 409.
func TestE2E_PlanMove_PricesAgainWhenAPlanSetCommitsFirst(t *testing.T) {
	r := newLagRigBare(t, 0)
	ctx, admin := t.Context(), testutil.AdminPool(t)

	hold := holdCustomerRulesLock(t, ctx, admin, r)
	set := r.start(http.MethodPost, r.planPath(), dayAt(10, 0), map[string]any{"plan_id": r.planA})
	testutil.WaitForLockWaitersOrDone(t, ctx, admin, "", 1, set.done)
	move := r.start(http.MethodPost, r.planPath(), dayAt(10, 1), map[string]any{"plan_id": r.planB})
	testutil.WaitForLockWaitersOrDone(t, ctx, admin, "", 2, move.done)
	release(t, hold)

	codeS, rawS := set.wait(t, "the plan set")
	codeM, rawM := move.wait(t, "the move")
	if codeS != http.StatusOK || codeM != http.StatusOK {
		t.Fatalf("the plan set = %d %s, the move = %d %s; want 200 and 200", codeS, rawS, codeM, rawM)
	}
	if got := r.customerField(r.custID, "plan_id"); got != r.planB || r.liveSubs(r.custID) != 1 {
		t.Fatalf("customer on %v with %d live records, want plan B and 1", got, r.liveSubs(r.custID))
	}
}

// A plan archived while a move waits for it: the move reads the plan again
// under the customer-rules lock, FOR KEY SHARE, so it waits for the archive
// and then refuses it, and the customer keeps their plan.
//
// Mutation-verify: drop the archived case from CreateOnPlanTx's plan read →
// the move answers 200 on an archived plan.
func TestE2E_PlanMove_PlanArchivedMeanwhile(t *testing.T) {
	r := newLagRigBare(t, 0)
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", lagP0, map[string]any{"plan_id": r.planA}, http.StatusOK)
	sub := r.activeSubID()
	ctx, admin := t.Context(), testutil.AdminPool(t)

	archive := holdPlanRow(t, ctx, admin, r.planB)
	if _, err := archive.ExecContext(ctx, `UPDATE plans SET status = 'archived' WHERE id = $1`, r.planB); err != nil {
		t.Fatalf("archive plan B: %v", err)
	}
	move := r.start(http.MethodPost, "/v1/customers/"+r.custID+"/plan", uwDay, map[string]any{"plan_id": r.planB})
	testutil.WaitForLockWaitersOrDone(t, ctx, admin, "", 1, move.done)
	if err := archive.Commit(); err != nil {
		t.Fatalf("commit the archive: %v", err)
	}

	code, raw := move.wait(t, "the move")
	wantAPIError(t, code, raw, http.StatusConflict, "invalid_state", "archived")
	if r.activeSubID() != sub || len(r.invoicesOf(sub)) != 0 {
		t.Fatalf("the refused move ended %s or billed it", sub)
	}
}
