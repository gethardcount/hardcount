package credit_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Every writer of customer_credit_ledger waits for the customer's credit
// lock before it writes the ledger or reads a value it writes
// (credit.PostgresStore.LockCustomerCreditTx). The test holds that lock on
// another connection, starts one writer, and finds the writer's backend
// waiting for the lock's key. That backend must hold no lock on the ledger
// table yet: a read leaves AccessShareLock and a write RowExclusiveLock until
// the transaction ends. The top-up hold and the retire look the grant up by
// the top-up that funded it before the lock, which the rule allows, so for
// them only a write fails. Then the test lets the lock go and checks the
// balance.
//
// "It waits" alone would not do: the expiry, the return and the retire
// append through insertEntryInTx, which takes the lock again, so one whose
// own lock is gone would write first and then wait there.
//
// Mutation-verify: delete the LockCustomerCreditTx call in one writer → its
// case fails, holding a lock on the ledger or not waiting at all.
func TestLedgerWriters_WaitForTheCreditLockFirst(t *testing.T) {
	rig := newReturnRig(t, "Ledger Lock")
	admin := testutil.AdminPool(t)
	writers := []struct {
		name       string
		readsFirst bool // finds its row before the lock: only a write is refused
		// setup seeds the customer and returns the writer and the balance
		// it leaves.
		setup func(r *returnRig, cust string) (write func() error, balance int64)
	}{
		{"grant", false, func(r *returnRig, cust string) (func() error, int64) {
			return func() error {
				_, err := r.svc.Grant(r.ctx, r.tenantID, credit.GrantInput{Currency: "USD", CustomerID: cust, AmountCents: 1000, Description: "grant"})
				return err
			}, 1000
		}},
		{"deduction", false, func(r *returnRig, cust string) (func() error, int64) {
			r.grant(cust, 1000, nil, "")
			return func() error {
				_, err := r.store.AdjustAtomic(r.ctx, r.tenantID, cust, "USD", "deduction", -300)
				return err
			}, 700
		}},
		{"drain", false, func(r *returnRig, cust string) (func() error, int64) {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 400)
			return func() error {
				n, err := r.store.ApplyToInvoiceAtomic(r.ctx, r.tenantID, cust, inv, "drain", 400, time.Time{})
				if err == nil && n != 400 {
					err = fmt.Errorf("drew %d, want 400", n)
				}
				return err
			}, 600
		}},
		{"expiry", false, func(r *returnRig, cust string) (func() error, int64) {
			later := time.Now().Add(time.Hour)
			g := r.grant(cust, 1000, &later, "")
			r.backdate(g, time.Now().Add(-time.Hour))
			return func() error {
				n, err := r.store.ExpireGrantAtomic(r.ctx, r.tenantID, cust, g)
				if err == nil && n != 1000 {
					err = fmt.Errorf("expired %d, want 1000", n)
				}
				return err
			}, 0
		}},
		{"void", false, func(r *returnRig, cust string) (func() error, int64) {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 600)
			r.apply(cust, inv, 600)
			return r.txWriter(func(tx *sql.Tx) error {
				_, err := r.svc.ReverseForInvoiceTx(r.ctx, tx, r.tenantID, cust, inv, "")
				return err
			}), 1000
		}},
		{"return", false, func(r *returnRig, cust string) (func() error, int64) {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 600)
			r.apply(cust, inv, 600)
			return r.txWriter(func(tx *sql.Tx) error {
				_, _, err := r.store.ReturnCreditTx(r.ctx, tx, r.tenantID, credit.ReturnEntry{
					CustomerID: cust, InvoiceID: inv, Currency: "USD", AmountCents: 600, Description: "return"})
				return err
			}), 1000
		}},
		{"top-up hold", true, func(r *returnRig, cust string) (func() error, int64) {
			topup := r.topupGrant(cust)
			return r.txWriter(func(tx *sql.Tx) error {
				_, _, found, err := r.svc.LockTopupGrantAndBalanceTx(r.ctx, tx, r.tenantID, topup, time.Now())
				if err == nil && !found {
					err = errors.New("no grant found")
				}
				return err
			}), 1000
		}},
		{"retire", true, func(r *returnRig, cust string) (func() error, int64) {
			topup := r.topupGrant(cust)
			return r.txWriter(func(tx *sql.Tx) error {
				_, err := r.svc.RetireForTopupNoteTx(r.ctx, tx, r.tenantID, topup, "hc_cn_lock", "CN-LOCK", 300, 270, 900, false)
				return err
			}), 700
		}},
	}
	for i, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			r := *rig
			r.t = t
			cust := r.customer(fmt.Sprintf("ledger_lock_%d", i))
			write, balance := w.setup(&r, cust)
			key := r.tenantID + ":" + cust
			release := testutil.HoldLock(t, admin, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
			result := make(chan error, 1)
			finished := make(chan struct{})
			go func() { result <- write(); close(finished) }()

			if pid := creditLockWaiter(t, r.ctx, admin, key, finished); pid == 0 {
				t.Errorf("%s finished while the credit lock was held", w.name)
			} else {
				for _, mode := range ledgerLocks(t, r.ctx, admin, pid) {
					if !w.readsFirst || mode == "RowExclusiveLock" {
						t.Errorf("%s holds %s on customer_credit_ledger while it waits for the credit lock", w.name, mode)
					}
				}
			}
			release()
			select {
			case err := <-result:
				if err != nil {
					t.Fatalf("%s: %v", w.name, err)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("%s did not finish after the credit lock was released", w.name)
			}
			if got := r.balance(cust); got != balance {
				t.Errorf("balance %d, want %d", got, balance)
			}
			r.checkLedger(cust)
		})
	}
}

// creditLockWaiter returns the backend waiting for the credit lock with key,
// or 0 when the writer finished first. It finds the backend by the lock's key
// in pg_locks, not by its statement: every advisory lock has the same text.
// Postgres shows a bigint key's high half in classid and its low half in
// objid, with objsubid 1.
func creditLockWaiter(t *testing.T, ctx context.Context, admin *sql.DB, key string, finished <-chan struct{}) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-finished:
			return 0
		default:
		}
		var pid int
		err := admin.QueryRowContext(ctx, `
			SELECT pid FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)`, key).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read pg_locks: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("no backend waited for the credit lock within 15s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ledgerLocks returns the modes of the locks backend pid holds on the ledger
// table.
func ledgerLocks(t *testing.T, ctx context.Context, admin *sql.DB, pid int) []string {
	t.Helper()
	rows, err := admin.QueryContext(ctx, `SELECT mode FROM pg_locks WHERE pid = $1 AND relation = 'customer_credit_ledger'::regclass`, pid)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var modes []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			t.Fatalf("scan pg_locks: %v", err)
		}
		modes = append(modes, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return modes
}

// topupGrant funds 1000 of a top-up's credit for cust and returns the
// top-up.
func (r *returnRig) topupGrant(cust string) string {
	r.t.Helper()
	topup := seedPayableInvoice(r.t, r.db, r.ctx, r.tenantID, cust, 900, "HC-LOCK-"+cust)
	if err := r.txWriter(func(tx *sql.Tx) error {
		_, err := r.svc.GrantCommitForInvoiceTx(r.ctx, tx, r.tenantID, cust, topup, "", "USD", 1000, nil)
		return err
	})(); err != nil {
		r.t.Fatalf("top-up grant: %v", err)
	}
	return topup
}

// txWriter returns a writer that runs f on its own tenant transaction and
// commits it.
func (r *returnRig) txWriter(f func(tx *sql.Tx) error) func() error {
	return func() error {
		tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
		if err != nil {
			return err
		}
		defer postgres.Rollback(tx)
		if err := f(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
}
