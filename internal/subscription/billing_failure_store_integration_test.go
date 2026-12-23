package subscription_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
)

func (s *bfSeed) record(id string, w subscription.BillingFailureWrite) bool {
	s.t.Helper()
	ok, err := s.store.RecordBillingFailure(s.ctx, s.tenantID, id, w)
	if err != nil {
		s.t.Fatalf("RecordBillingFailure(%s): %v", id, err)
	}
	return ok
}

// TestRecordBillingFailure_Guards locks each guard in the failure write's
// WHERE on real Postgres (ADR-119): a failure lands only on the work the
// failing attempt read.
//
// Mutation seams, each turning one subtest red:
//   - drop `<due> = $2`          → "due instant moved";
//   - drop `s.status = 'active'` → "canceled".
func TestRecordBillingFailure_Guards(t *testing.T) {
	s := newBFSeed(t, "rec")
	due := s.now.Add(-48 * time.Hour)
	write := func(dueSeen time.Time) subscription.BillingFailureWrite {
		return subscription.BillingFailureWrite{DueSeen: dueSeen, FailedAt: s.now, LastError: "recorded by the test"}
	}

	// The seed saved "seeded failure" an hour before now. The write replaces a
	// live record and one an earlier period left.
	for name, failedFor := range map[string]*time.Time{
		"first": nil, "again": &due, "over a stale record": ptr(due.Add(-30 * 24 * time.Hour)),
	} {
		t.Run("saved: "+name, func(t *testing.T) {
			id := s.sub(bfRow{id: "sub_rec_" + name, periodEnd: due, failedFor: failedFor})
			if !s.record(id, write(due)) {
				t.Fatal("a failure on due work was not written")
			}
			sub := s.get(id)
			if bf := sub.BillingFailure; bf == nil || !bf.FailedAt.Equal(s.now) || bf.LastError != "recorded by the test" {
				t.Fatalf("read back %+v", bf)
			}
			// The write touches only the three columns: updated_at is the seed's.
			if !sub.UpdatedAt.Equal(due.Add(-30 * 24 * time.Hour)) {
				t.Fatalf("updated_at moved to %s: the failure write must not touch it", sub.UpdatedAt)
			}
		})
	}

	t.Run("due instant moved", func(t *testing.T) {
		id := s.sub(bfRow{id: "sub_rec_moved", periodEnd: due})
		before := s.rawRecord(id)
		// The attempt read the previous close; another writer has billed it.
		if s.record(id, write(due.Add(-30*24*time.Hour))) {
			t.Fatal("a failure for a due instant the row no longer has was written")
		}
		if got := s.rawRecord(id); got != before {
			t.Fatalf("columns changed on a refused write: %s → %s", before, got)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		id := s.sub(bfRow{id: "sub_rec_canceled", status: "canceled", periodEnd: due})
		if s.record(id, write(due)) {
			t.Fatal("a failure was written on a canceled subscription")
		}
	})
}

// TestDueInstantWriters_VoidOrKeepTheRecord is the site-set table of ADR-119:
// every UPDATE of a subscriptions row, and what it does to a live
// billing-failure record. No writer touches the three columns. A writer that
// makes the failing work stop being due voids the record by moving the due
// instant (or the status); every other writer leaves it live.
//
// Each case also proves the columns themselves were not written, and (through
// bfSeed.get) that the Go rule and the SQL predicate agree about the row.
func TestDueInstantWriters_VoidOrKeepTheRecord(t *testing.T) {
	s := newBFSeed(t, "wr")
	day := 24 * time.Hour
	due := s.now.Add(-2 * day) // a close that is overdue
	closeTo := func(id string, start, end time.Time) error {
		sub := s.get(id)
		return s.store.WithTenantTx(s.ctx, s.tenantID, func(tx *sql.Tx) error {
			return s.store.ClosePeriodTx(s.ctx, tx, id, subscription.SnapshotOf(sub), start, end)
		})
	}

	cases := []struct {
		name     string
		row      bfRow
		act      func(id string) error
		wantLive bool
	}{
		// --- void: the due instant moves ---
		{"ClosePeriodTx advancing the period", bfRow{periodEnd: due, failedFor: &due}, func(id string) error {
			return closeTo(id, due, due.Add(30*day))
		}, false},
		// --- void: the row leaves active; the columns stay as evidence ---
		{"CancelTx", bfRow{periodEnd: due, failedFor: &due}, func(id string) error {
			_, err := subscriptiontest.Cancel(s.ctx, s.store, s.tenantID, id)
			return err
		}, false},

		// --- keep: the same work is still due ---
		{"ClosePeriodTx re-stamping the same period", bfRow{periodEnd: due, failedFor: &due}, func(id string) error {
			return closeTo(id, due.Add(-30*day), due)
		}, true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.row.id = "sub_wr_" + string(rune('a'+i))
			id := s.sub(c.row)
			if s.get(id).BillingFailure == nil {
				t.Fatal("seed: the record is not live before the writer runs")
			}
			before := s.rawRecord(id)
			if err := c.act(id); err != nil {
				t.Fatalf("writer: %v", err)
			}
			if got := s.rawRecord(id); got != before {
				t.Fatalf("the writer touched the billing_* columns: %s → %s", before, got)
			}
			if live := s.get(id).BillingFailure != nil; live != c.wantLive {
				t.Fatalf("record live after the writer = %v, want %v", live, c.wantLive)
			}
		})
	}
}

// TestList_BillingFailingFilter: GET /v1/subscriptions?billing=failing returns
// exactly the subscriptions with a live record, and its total
// counts the same set. Rows that only look like failures are left out: a
// record for a due instant the row no longer has, and the columns a canceled
// subscription keeps as evidence. GET /v1/customers?billing=failing, the list
// Home's count opens, returns those subscriptions' customers.
func TestList_BillingFailingFilter(t *testing.T) {
	s := newBFSeed(t, "list")
	due := s.now.Add(-48 * time.Hour)
	s.sub(bfRow{id: "sub_ls_healthy", periodEnd: due})
	s.sub(bfRow{id: "sub_ls_failing_2", periodEnd: due, failedFor: &due})
	s.sub(bfRow{id: "sub_ls_failing_1", periodEnd: due, failedFor: &due})
	s.sub(bfRow{id: "sub_ls_stale", periodEnd: due, failedFor: ptr(due.Add(-30 * 24 * time.Hour))})
	s.sub(bfRow{id: "sub_ls_canceled", status: "canceled", periodEnd: due, failedFor: &due})

	subs, total, err := s.store.List(s.ctx, subscription.ListFilter{
		TenantID: s.tenantID, Billing: subscription.ListBillingFailing, Sort: "display_name", SortDir: "asc",
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got := ids(subs); total != 2 || len(got) != 2 || got[0] != "sub_ls_failing_1" || got[1] != "sub_ls_failing_2" {
		t.Fatalf("billing=failing returned %v (total %d), want [sub_ls_failing_1 sub_ls_failing_2] and 2", got, total)
	}
	for _, sub := range subs {
		if sub.BillingFailure == nil {
			t.Fatalf("%s is in the failing list but reads no billing_failure", sub.ID)
		}
	}
	// It composes with the exact-match status filter.
	if _, total, err := s.store.List(s.ctx, subscription.ListFilter{TenantID: s.tenantID, Billing: subscription.ListBillingFailing, Status: "canceled"}); err != nil || total != 0 {
		t.Fatalf("billing=failing&status=canceled: total=%d err=%v, want 0", total, err)
	}
	// Control: no filter returns all five.
	if _, total, err := s.store.List(s.ctx, subscription.ListFilter{TenantID: s.tenantID}); err != nil || total != 5 {
		t.Fatalf("unfiltered: total=%d err=%v, want 5", total, err)
	}

	custs, total, err := customer.NewPostgresStore(s.db).List(s.ctx, customer.ListFilter{
		TenantID: s.tenantID, Failing: true, Sort: "display_name", SortDir: "asc",
	})
	if err != nil {
		t.Fatalf("customer list: %v", err)
	}
	if total != 2 || len(custs) != 2 || custs[0].ID != "cus_sub_ls_failing_1" || custs[1].ID != "cus_sub_ls_failing_2" {
		t.Fatalf("customers billing=failing returned %v (total %d), want cus_sub_ls_failing_1 and cus_sub_ls_failing_2", custs, total)
	}
}
