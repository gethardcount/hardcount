package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_EndPlanDeadlock_AnswersConflict_ResendCancels: ending a plan
// (DELETE /v1/customers/{id}/plan) that Postgres stops to break a real
// deadlock answers 409 concurrent_change, and the same request sent again then
// cancels once (ADR-136). A DELETE carries no Idempotency-Key, so that a
// refused write is not stored under a key is proven by the move in
// internal/subscription's TestDeadlockLoss_AnswersConflict_NotStored.
//
// The cancel holds the subscription row from its first statement and takes
// the account's invoice-number row when it numbers its final invoice. The
// test's own session holds that number row, waits for the cancel to queue on
// it, then asks for the subscription row the cancel holds. The test's session
// waits 10s before its deadlock check and the server's sessions 1s, so the
// cancel's check runs first and Postgres aborts the cancel.
//
// Fixture (lagRig): plan A at 1c a call, period [Apr 1, May 1). The cancel on
// Apr 11 bills the 1000 calls before it: a 1000c final invoice.
//
// It also proves the driver's 40P01 reaches the handler with its chain
// intact: a layer that swallowed it and ran another statement would turn it
// into 25P02 (transaction aborted), which answers 500.
//
// Mutation-verify: drop respond.ConcurrentChangeAsConflict from the plan handler →
// the first answer is a 500.
func TestE2E_EndPlanDeadlock_AnswersConflict_ResendCancels(t *testing.T) {
	r := newLagRig(t)
	r.ingest(lagP0.AddDate(0, 0, 5), 1000)
	cancelAt := lagP0.AddDate(0, 0, 10)
	path := "/v1/customers/" + r.custID + "/plan"
	canceledEvents := func() int {
		return flowCount(t, r.db, `SELECT count(*) FROM webhook_outbox
			WHERE event_type = $1 AND payload->'subscription'->>'id' = $2`, domain.EventSubscriptionCanceled, r.subID)
	}
	finalInvoices := func() []lagInvoice {
		var out []lagInvoice
		for _, inv := range r.invoices() {
			if inv.reason == string(domain.BillingReasonSubscriptionCancel) {
				out = append(out, inv)
			}
		}
		return out
	}

	ctx := t.Context()
	admin := testutil.AdminPool(t)
	numbers, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = numbers.Rollback() }()
	if _, err := numbers.ExecContext(ctx, `SET LOCAL deadlock_timeout = '10s'`); err != nil {
		t.Fatalf("deadlock_timeout: %v", err)
	}
	var pid int
	if err := numbers.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	// The upsert locks the account's number row whether or not it exists yet.
	if _, err := numbers.ExecContext(ctx, `
		INSERT INTO tenant_settings (tenant_id) VALUES ($1)
		ON CONFLICT (tenant_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id`, r.tenantID); err != nil {
		t.Fatalf("lock the invoice-number row: %v", err)
	}

	type answer struct {
		code int
		raw  []byte
	}
	done := make(chan answer, 1)
	go func() {
		code, raw := r.do(http.MethodDelete, path, cancelAt, nil)
		done <- answer{code, raw}
	}()
	waitBlockedBy(t, ctx, admin, pid)
	// Closes the cycle. Postgres aborts the cancel, which frees the row.
	if _, err := numbers.ExecContext(ctx, `UPDATE subscriptions SET updated_at = updated_at WHERE id = $1`, r.subID); err != nil {
		t.Fatalf("the test's own session was chosen as the deadlock victim (the interleaving was not reached): %v", err)
	}
	if err := numbers.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	var first answer
	select {
	case first = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the cancel never answered")
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(first.raw, &env)
	if first.code != http.StatusConflict || env.Error.Code != "concurrent_change" {
		t.Fatalf("end that lost the deadlock: %d %s, want 409 concurrent_change from the handler", first.code, first.raw)
	}
	if s := r.sub(); s.Status != domain.SubscriptionActive {
		t.Fatalf("after the lost cancel: subscription %s, want active", s.Status)
	}
	if invs := finalInvoices(); len(invs) != 0 {
		r.logInvoices(invs)
		t.Fatalf("%d final invoices after the lost cancel, want 0", len(invs))
	}
	if n := canceledEvents(); n != 0 {
		t.Fatalf("%d subscription.canceled rows after the lost cancel, want 0", n)
	}

	if code, raw := r.do(http.MethodDelete, path, cancelAt, nil); code != http.StatusOK {
		t.Fatalf("resend: %d %s, want 200", code, raw)
	}
	if s := r.sub(); s.Status != domain.SubscriptionCanceled {
		t.Fatalf("after the resend: subscription %s, want canceled", s.Status)
	}
	if invs := finalInvoices(); len(invs) != 1 || invs[0].subtotal != 1000 {
		r.logInvoices(invs)
		t.Fatalf("after the resend: %d final invoices, want one of 1000c (the 1000 calls before the cancel)", len(invs))
	}
	if n := canceledEvents(); n != 1 {
		t.Fatalf("%d subscription.canceled rows, want 1", n)
	}
}

// waitBlockedBy returns once some backend waits for a lock that the backend
// pid holds.
func waitBlockedBy(t *testing.T, ctx context.Context, admin *sql.DB, pid int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var n int
		if err := admin.QueryRowContext(ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend waited for a lock that backend %d holds within 30s", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
