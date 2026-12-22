package credit_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Every writer of customer_credit_ledger waits for the customer's credit
// lock before it writes the ledger or reads a ledger figure it uses
// (credit.PostgresStore.LockCustomerCreditTx). The test holds that lock on a
// transaction of its own, starts one writer, and finds the writer's backend
// waiting for the lock's key. That backend must hold no lock on the ledger
// table yet: a read leaves AccessShareLock and a write RowExclusiveLock until
// the transaction ends. Then the test commits its transaction, which lets
// the lock go, and checks what the writer wrote.
//
// The top-up hold and the take-back look the grant up by the top-up that
// funded it before the lock, which the rule allows, so for them only a lock
// other than AccessShareLock fails. What shows that they read the grant's
// figures after the lock: the test's transaction takes 100 of the grant while
// it holds the lock, and each checks that its figures count those 100.
//
// "It waits" alone would not do: the expiry, the return and the take-back
// append through insertEntryInTx, which takes the lock again, so one whose
// own lock is gone would write first and then wait there.
//
// Mutation-verify: delete the LockCustomerCreditTx call in one writer → its
// case fails, holding a lock on the ledger or not waiting at all. Move
// LockCommitGrantTx's re-read above its lock, or delete it → the top-up hold
// and the take-back fail on their figures.
func TestLedgerWriters_WaitForTheCreditLockFirst(t *testing.T) {
	rig := newReturnRig(t, "Ledger Lock")
	admin := testutil.AdminPool(t)
	writers := []struct {
		name       string
		readsFirst bool // finds its row before the lock: only a read is allowed
		setup      func(r *returnRig, cust string) ledgerWrite
	}{
		{"grant", false, func(r *returnRig, cust string) ledgerWrite {
			return ledgerWrite{balance: 1000, write: func() error {
				_, err := r.svc.Grant(r.ctx, r.tenantID, credit.GrantInput{Currency: "USD", CustomerID: cust, AmountCents: 1000, Description: "grant"})
				return err
			}}
		}},
		{"deduction", false, func(r *returnRig, cust string) ledgerWrite {
			r.grant(cust, 1000, nil, "")
			return ledgerWrite{balance: 700, write: func() error {
				_, err := r.store.AdjustAtomicAudited(r.ctx, r.tenantID, cust, "USD", "deduction", -300, nil)
				return err
			}}
		}},
		{"drain", false, func(r *returnRig, cust string) ledgerWrite {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 400)
			return ledgerWrite{balance: 600, write: func() error {
				n, err := r.store.ApplyToInvoiceAtomic(r.ctx, r.tenantID, cust, inv, "drain", 400, time.Time{})
				if err == nil && n != 400 {
					err = fmt.Errorf("drew %d, want 400", n)
				}
				return err
			}}
		}},
		{"expiry", false, func(r *returnRig, cust string) ledgerWrite {
			later := time.Now().Add(time.Hour)
			g := r.grant(cust, 1000, &later, "")
			r.backdate(g, time.Now().Add(-time.Hour))
			return ledgerWrite{balance: 0, write: func() error {
				n, err := r.store.ExpireGrantAtomic(r.ctx, r.tenantID, cust, g)
				if err == nil && n != 1000 {
					err = fmt.Errorf("expired %d, want 1000", n)
				}
				return err
			}}
		}},
		{"void", false, func(r *returnRig, cust string) ledgerWrite {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 600)
			r.apply(cust, inv, 600)
			return ledgerWrite{balance: 1000, write: r.txWriter(func(tx *sql.Tx) error {
				_, err := r.svc.ReverseForInvoiceTx(r.ctx, tx, r.tenantID, cust, inv, "")
				return err
			})}
		}},
		{"return", false, func(r *returnRig, cust string) ledgerWrite {
			r.grant(cust, 1000, nil, "")
			inv := r.invoice(cust, 600)
			r.apply(cust, inv, 600)
			return ledgerWrite{balance: 1000, write: r.txWriter(func(tx *sql.Tx) error {
				_, _, err := r.store.ReturnCreditTx(r.ctx, tx, r.tenantID, credit.ReturnEntry{
					CustomerID: cust, InvoiceID: inv, Currency: "USD", AmountCents: 600, Description: "return"})
				return err
			})}
		}},
		{"top-up hold", true, func(r *returnRig, cust string) ledgerWrite {
			topup := r.topupGrant(cust)
			return ledgerWrite{balance: 900, held: r.takeBack100(topup), write: r.txWriter(func(tx *sql.Tx) error {
				g, _, found, err := r.svc.LockTopupGrantAndBalanceTx(r.ctx, tx, r.tenantID, topup, time.Now())
				if err == nil && (!found || g.LiveRemainingCents != 900) {
					err = fmt.Errorf("found %v, remaining %d; want 900, without the 100 taken while the lock was held", found, g.LiveRemainingCents)
				}
				return err
			})}
		}},
		{"take back", true, func(r *returnRig, cust string) ledgerWrite {
			topup := r.topupGrant(cust)
			return ledgerWrite{balance: 600, held: r.takeBack100(topup), write: r.txWriter(func(tx *sql.Tx) error {
				if err := r.svc.TakeBackForTopupNoteTx(r.ctx, tx, r.tenantID, domain.TopupTakeBack{
					InvoiceID: topup, CreditNoteID: "hc_cn_lock", CreditNoteNumber: "CN-LOCK",
					CreditCents: 300, RefundedGrossCents: 270, GrossPaidCents: 900,
				}); err != nil {
					return err
				}
				g, _, found, err := r.svc.TopupGrantAndBalanceTx(r.ctx, tx, r.tenantID, topup, time.Now())
				if err == nil && (!found || g.LiveRemainingCents != 600 || g.TakenBackByNotesCents != 400) {
					err = fmt.Errorf("found %v, remaining %d, taken back %d; want 600 and 400, counting the 100 taken while the lock was held", found, g.LiveRemainingCents, g.TakenBackByNotesCents)
				}
				return err
			})}
		}},
	}
	for i, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(rig.ctx, time.Minute)
			defer cancel()
			r := *rig
			r.t, r.ctx = t, ctx
			cust := r.customer(fmt.Sprintf("ledger_lock_%d", i))
			lw := w.setup(&r, cust)
			key := r.tenantID + ":" + cust
			release := r.holdCreditLock(key, lw.held)
			result := make(chan error, 1)
			finished := make(chan struct{})
			go func() { result <- lw.write(); close(finished) }()

			if pid := testutil.WaitForAdvisoryLockWaiter(t, ctx, admin, key, finished); pid == 0 {
				t.Errorf("%s finished while the credit lock was held", w.name)
			} else {
				for _, mode := range ledgerLocks(t, ctx, admin, pid) {
					if !w.readsFirst || mode != "AccessShareLock" {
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
			case <-ctx.Done():
				t.Fatalf("%s did not finish after the credit lock was released", w.name)
			}
			if got := r.balance(cust); got != lw.balance {
				t.Errorf("balance %d, want %d", got, lw.balance)
			}
			r.checkLedger(cust)
		})
	}
}

// ledgerWrite is one writer of the ledger, as a case sets it up.
type ledgerWrite struct {
	write   func() error
	balance int64 // the balance after write
	// held, when set, writes on the transaction that holds the credit lock,
	// before the writer starts. It commits when the lock is released.
	held func(tx *sql.Tx) error
}

// holdCreditLock takes the credit lock with key on a tenant transaction,
// runs held on it when set, and returns a func that commits it.
func (r *returnRig) holdCreditLock(key string, held func(tx *sql.Tx) error) (release func()) {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	r.t.Cleanup(func() { postgres.Rollback(tx) })
	if _, err := tx.ExecContext(r.ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		r.t.Fatalf("hold the credit lock: %v", err)
	}
	if held != nil {
		if err := held(tx); err != nil {
			r.t.Fatalf("write while holding the credit lock: %v", err)
		}
	}
	return func() {
		if err := tx.Commit(); err != nil {
			r.t.Errorf("commit the lock's holder: %v", err)
		}
	}
}

// takeBack100 takes 100 of the credit the top-up granted, on the caller's
// transaction, as a note on the top-up does.
func (r *returnRig) takeBack100(topup string) func(tx *sql.Tx) error {
	return func(tx *sql.Tx) error {
		return r.svc.TakeBackForTopupNoteTx(r.ctx, tx, r.tenantID, domain.TopupTakeBack{
			InvoiceID: topup, CreditNoteID: "hc_cn_held", CreditNoteNumber: "CN-HELD",
			CreditCents: 100, RefundedGrossCents: 90, GrossPaidCents: 900,
		})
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
