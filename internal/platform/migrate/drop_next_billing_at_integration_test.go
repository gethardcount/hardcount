package migrate

import (
	"context"
	"strings"
	"testing"
)

// nextBillingAtVersion is 00308_drop_next_billing_at.sql; 00309 builds the
// index on the period end.
const nextBillingAtVersion = 308

// The upgrade stops while an active subscription's next_billing_at is not
// its period end: another time, none, or one with no period end. It names
// each and changes nothing. The upgrade note's query lists the same rows,
// and its statement clears each one. A canceled row, and an active row with
// neither, do not stop it. Down brings the column back as each row's period
// end, with its index and comment, and Up runs again.
func TestDropNextBillingAt_StopsWhileASubscriptionIsDueAtAnotherTime(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_drop_next_billing_at")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, nextBillingAtVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_n', 'Next', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name)
 SELECT 'cus_' || c, 'ten_n', c, c FROM unnest(ARRAY['ok', 'early', 'none', 'noend', 'noperiod', 'gone']) c;
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_n', 'ten_n', 'n', 'N', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_ok', 'ten_n', 'ok', 'S', 'cus_ok', 'active', 'pln_n', NULL, '2026-10-01Z', '2026-10-01Z', '2026-11-01Z', '2026-11-01Z'),
 ('sub_early', 'ten_n', 'early', 'S', 'cus_early', 'active', 'pln_n', NULL, '2026-10-01Z', '2026-10-01Z', '2026-11-01Z', '2026-10-15Z'),
 ('sub_noend', 'ten_n', 'noend', 'S', 'cus_noend', 'active', 'pln_n', NULL, '2026-10-01Z', '2026-10-01Z', NULL, '2026-11-01Z'),
 ('sub_noperiod', 'ten_n', 'noperiod', 'S', 'cus_noperiod', 'active', 'pln_n', NULL, '2026-10-01Z', NULL, NULL, NULL),
 ('sub_gone', 'ten_n', 'gone', 'S', 'cus_gone', 'canceled', 'pln_n', '2026-10-20Z', '2026-10-01Z', '2026-10-01Z', '2026-11-01Z', '2026-10-01Z');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_none', 'ten_n', 'none', 'S', 'cus_none', 'active', 'pln_n', '2026-10-01Z', '2026-10-01Z', '2026-11-01Z', NULL);`)

	listed := noteBlock(t, "00308", "**Before you upgrade, run the query below,**")
	fix := noteBlock(t, "00308", "To give a row its period end")
	stops := func(want ...string) {
		t.Helper()
		got := onePlanScalar[*string](t, db, `SELECT string_agg(id || ' ' || mode, ', ' ORDER BY id) FROM (`+listed+`) n`)
		if strings.Join(want, ", ") != deref(got) {
			t.Errorf("the note's query lists %q, want %q", deref(got), want)
		}
		err := up(ctx, dsn, migrationFiles())
		if err == nil {
			t.Fatalf("Up ran, want it stopped by %v", want)
		}
		for _, w := range want {
			id, mode, _ := strings.Cut(w, " ")
			if !strings.Contains(err.Error(), "\n  account ten_n, "+mode+" mode: subscription "+id+",") {
				t.Errorf("Up's error does not name %s:\n%v", w, err)
			}
		}
		if n := strings.Count(err.Error(), "\n  account "); n != len(want) || !strings.Contains(err.Error(), "docs/upgrades.md#migration-00308-a-subscription-is-due-at-its-period-end") {
			t.Errorf("%d rows named, want %d and the upgrade note:\n%v", n, len(want), err)
		}
		if !columnExists(t, db, "subscriptions", "next_billing_at") {
			t.Error("the stopped upgrade dropped the column")
		}
	}
	stops("sub_early live", "sub_noend live", "sub_none test")
	execBypass(t, db, strings.ReplaceAll(fix, "<id>", "sub_early"))
	stops("sub_noend live", "sub_none test")
	execBypass(t, db, strings.ReplaceAll(fix, "<id>", "sub_noend"))
	execBypass(t, db, strings.ReplaceAll(fix, "<id>", "sub_none"))
	if got := onePlanScalar[int](t, db, `SELECT count(*) FROM (`+listed+`) n`); got != 0 {
		t.Errorf("the note's query lists %d rows after the fixes, want none", got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up with every active row due at its period end: %v", err)
	}
	if columnExists(t, db, "subscriptions", "next_billing_at") || tableExists(t, db, "public.idx_subscriptions_next_billing") || !indexValid(t, db, "idx_subscriptions_period_end_due") {
		t.Error("after the Up, want next_billing_at and its index gone and a valid period-end index")
	}
	failedForComment := `SELECT col_description('subscriptions'::regclass, (SELECT attnum FROM pg_attribute WHERE attrelid = 'subscriptions'::regclass AND attname = 'billing_failed_for'))`
	if got := onePlanScalar[string](t, db, failedForComment); !strings.Contains(got, "equals current_billing_period_end") {
		t.Errorf("billing_failed_for's comment after the Up: %s", got)
	}

	if _, err := down(ctx, dsn, migrationFiles(), nextBillingAtVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanScalar[string](t, db, `SELECT string_agg(id || ' ' || COALESCE(to_char(next_billing_at AT TIME ZONE 'UTC', 'MM-DD'), '-'), ', ' ORDER BY id) FROM subscriptions`); got != "sub_early 11-01, sub_gone 11-01, sub_noend -, sub_none 11-01, sub_noperiod -, sub_ok 11-01" {
		t.Errorf("next_billing_at after the Down: %s, want each row's period end", got)
	}
	if !indexValid(t, db, "idx_subscriptions_next_billing") || tableExists(t, db, "public.idx_subscriptions_period_end_due") {
		t.Error("after the Down, want the next_billing_at index back and the period-end index gone")
	}
	if got := onePlanScalar[string](t, db, failedForComment); !strings.Contains(got, "equals next_billing_at") {
		t.Errorf("billing_failed_for's comment after the Down: %s", got)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
