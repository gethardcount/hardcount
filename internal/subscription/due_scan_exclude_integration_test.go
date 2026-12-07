package subscription_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestDueScans_ExcludeAppliesBeforeLimit locks the exclusion the billing drain
// relies on (P27). Each scan is asked for ONE row with the oldest due sub
// excluded, and must return the second-oldest. A filter applied after the
// LIMIT (or no filter) returns the excluded sub or nothing, and the drain's
// next page would be the same failing sub again.
//
// Mutation seam: drop `AND NOT (s.id = ANY(...))` from either query and its
// subtest fails.
func TestDueScans_ExcludeAppliesBeforeLimit(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := subscription.NewPostgresStore(db)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling)

	const tenantID = "hc_ten_dueexcl"
	wallNow := time.Now().UTC().Truncate(time.Microsecond)

	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	mustExec(`SELECT set_config('app.livemode', 'off', true)`)
	mustExec(`INSERT INTO tenants (id, name, status) VALUES ($1, 'DueExclude', 'active')`, tenantID)
	mustExec(`INSERT INTO plans (id, tenant_id, code, name, livemode) VALUES ('pln_de', $1, 'de', 'DueExclude', false)`, tenantID)
	// Each subscription has its own customer: a customer has one plan.
	seedSub := func(id string, nextBillingAt time.Time) {
		mustExec(`INSERT INTO customers (id, tenant_id, external_id, display_name, email, created_at, updated_at)
			VALUES ('cus_' || $1, $2, $1, $1, '', $3, $3)`, id, tenantID, wallNow)
		mustExec(`INSERT INTO subscriptions (
			id, tenant_id, code, display_name, customer_id, plan_id, status,
			current_billing_period_start, current_billing_period_end, next_billing_at,
			livemode, created_at, updated_at
		) VALUES ($1, $2, $1, $1, 'cus_' || $1, 'pln_de', 'active', $3, $4, $4, false, $3, $3)`,
			id, tenantID, nextBillingAt.Add(-30*24*time.Hour), nextBillingAt)
	}
	// Wall subs, oldest first. Ages far past any other test's seed, so these
	// two are the oldest due wall subs in the test-mode partition.
	seedSub("sub_de_oldest", wallNow.Add(-3000*24*time.Hour))
	seedSub("sub_de_second", wallNow.Add(-2999*24*time.Hour))
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	cases := []struct {
		name, excluded, want string
		scan                 func(exclude []string) ([]string, error)
	}{
		{"GetDueBilling", "sub_de_oldest", "sub_de_second", func(ex []string) ([]string, error) {
			subs, err := store.GetDueBilling(ctx, wallNow, wallNow, ex, 1)
			return ids(subs), err
		}},
		{"GetDueBillingForTenant", "sub_de_oldest", "sub_de_second", func(ex []string) ([]string, error) {
			subs, err := store.GetDueBillingForTenant(ctx, tenantID, wallNow, wallNow, ex, 1)
			return ids(subs), err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Control: without the exclusion the oldest sub is the page.
			got, err := c.scan(nil)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(got) != 1 || got[0] != c.excluded {
				t.Fatalf("control: got %v, want [%s] (the oldest due sub)", got, c.excluded)
			}
			got, err = c.scan([]string{c.excluded})
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(got) != 1 || got[0] != c.want {
				t.Fatalf("got %v, want [%s]: the excluded sub must be skipped before the LIMIT", got, c.want)
			}
		})
	}
}

func ids(subs []domain.Subscription) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = s.ID
	}
	return out
}
