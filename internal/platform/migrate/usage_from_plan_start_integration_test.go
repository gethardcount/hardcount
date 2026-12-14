package migrate

import (
	"context"
	"strings"
	"testing"
)

// usageFromPlanStartVersion is 00311_usage_from_plan_start.sql.
const usageFromPlanStartVersion = 311

// The upgrade moves a subscription's rows to its started_at when another
// subscription of the customer stopped billing after its first row started
// and no later than its start: in an open first period (a move, and an end
// then a new plan the same day), in a closed one, and on an ended
// subscription, where a row that ended before the start is left empty. A
// first period with no such end keeps its 00:00 row. It stops, changing
// nothing, while an active subscription has time not invoiced yet that
// another one billed: an overlap, or one with no started_at. The note's
// queries list the usage no longer billed and the subscriptions that stop
// it. Down puts the moved rows back, and Up runs again.
func TestUsageFromPlanStart_MovesTheRowsTheFloorKeptApart(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_usage_from_plan_start")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, usageFromPlanStartVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	// Day D is 10 April; the other plan ends at 14:13 that day.
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_u', 'Usage', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name)
 SELECT 'cus_' || c, 'ten_u', c, c FROM unnest(ARRAY['move', 'gap', 'plain', 'closed', 'ended', 'overlap', 'nostart']) c;
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_u', 'ten_u', 'u', 'U', 'USD');
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_u', 'ten_u', 'calls', 'Calls');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES ('prc_u', 'ten_u', 'pln_u', 'mtr_u');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end) VALUES
 ('sub_move_a', 'ten_u', 'move-a', 'S', 'cus_move', 'canceled', 'pln_u', '2026-04-10 14:13Z', '2026-04-01Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_move', 'ten_u', 'move', 'S', 'cus_move', 'active', 'pln_u', NULL, '2026-04-10 14:13Z', '2026-04-10Z', '2026-05-01Z'),
 ('sub_gap_a', 'ten_u', 'gap-a', 'S', 'cus_gap', 'canceled', 'pln_u', '2026-04-10 14:13Z', '2026-04-01Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_gap', 'ten_u', 'gap', 'S', 'cus_gap', 'active', 'pln_u', NULL, '2026-04-10 16:04Z', '2026-04-10Z', '2026-05-01Z'),
 ('sub_plain', 'ten_u', 'plain', 'S', 'cus_plain', 'active', 'pln_u', NULL, '2026-04-10 16:04Z', '2026-04-10Z', '2026-05-01Z'),
 ('sub_closed_a', 'ten_u', 'closed-a', 'S', 'cus_closed', 'canceled', 'pln_u', '2026-03-10 14:13Z', '2026-03-01Z', '2026-03-01Z', '2026-04-01Z'),
 ('sub_closed', 'ten_u', 'closed', 'S', 'cus_closed', 'active', 'pln_u', NULL, '2026-03-10 16:04Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_ended_a', 'ten_u', 'ended-a', 'S', 'cus_ended', 'canceled', 'pln_u', '2026-04-10 14:13Z', '2026-04-01Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_ended', 'ten_u', 'ended', 'S', 'cus_ended', 'canceled', 'pln_u', '2026-04-10 18:00Z', '2026-04-10 16:04Z', '2026-04-10Z', '2026-05-01Z'),
 ('sub_overlap_a', 'ten_u', 'overlap-a', 'S', 'cus_overlap', 'canceled', 'pln_u', '2026-04-10 15:00Z', '2026-04-01Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_overlap', 'ten_u', 'overlap', 'S', 'cus_overlap', 'active', 'pln_u', NULL, '2026-04-10 14:13Z', '2026-04-10Z', '2026-05-01Z'),
 ('sub_nostart_a', 'ten_u', 'nostart-a', 'S', 'cus_nostart', 'canceled', 'pln_u', '2026-04-10 14:13Z', '2026-04-01Z', '2026-04-01Z', '2026-05-01Z'),
 ('sub_nostart', 'ten_u', 'nostart', 'S', 'cus_nostart', 'active', 'pln_u', NULL, NULL, '2026-04-10Z', '2026-05-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_u', 'sub_move_a', 'pln_u', '2026-04-01Z', '2026-04-10 14:13Z', 'create'),
 ('ten_u', 'sub_move', 'pln_u', '2026-04-10Z', NULL, 'create'),
 ('ten_u', 'sub_gap_a', 'pln_u', '2026-04-01Z', '2026-04-10 14:13Z', 'create'),
 ('ten_u', 'sub_gap', 'pln_u', '2026-04-10Z', NULL, 'create'),
 ('ten_u', 'sub_plain', 'pln_u', '2026-04-10Z', NULL, 'create'),
 ('ten_u', 'sub_closed_a', 'pln_u', '2026-03-01Z', '2026-03-10 14:13Z', 'create'),
 ('ten_u', 'sub_closed', 'pln_u', '2026-03-10Z', NULL, 'create'),
 ('ten_u', 'sub_ended_a', 'pln_u', '2026-04-01Z', '2026-04-10 14:13Z', 'create'),
 ('ten_u', 'sub_ended', 'pln_u', '2026-04-10Z', '2026-04-10 15:00Z', 'create'),
 ('ten_u', 'sub_ended', 'pln_u', '2026-04-10 15:00Z', '2026-04-10 18:00Z', 'plan_change'),
 ('ten_u', 'sub_overlap_a', 'pln_u', '2026-04-01Z', '2026-04-10 15:00Z', 'create'),
 ('ten_u', 'sub_overlap', 'pln_u', '2026-04-10Z', NULL, 'create'),
 ('ten_u', 'sub_nostart_a', 'pln_u', '2026-04-01Z', '2026-04-10 14:13Z', 'create'),
 ('ten_u', 'sub_nostart', 'pln_u', '2026-04-10Z', NULL, 'create');
INSERT INTO usage_events (tenant_id, customer_id, meter_id, quantity, "timestamp") VALUES
 ('ten_u', 'cus_move', 'mtr_u', 10, '2026-04-10 11:00Z'),
 ('ten_u', 'cus_gap', 'mtr_u', 10, '2026-04-10 11:00Z'),
 ('ten_u', 'cus_gap', 'mtr_u', 5, '2026-04-10 15:00Z'),
 ('ten_u', 'cus_gap', 'mtr_u', 2, '2026-04-10 17:00Z'),
 ('ten_u', 'cus_plain', 'mtr_u', 7, '2026-04-10 11:00Z');
UPDATE usage_events SET properties = '{"model": "b"}' WHERE customer_id = 'cus_gap' AND quantity = 5;`)

	rows := `SELECT string_agg(subscription_id || ' ' || to_char(starts_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI') || '-' ||
	                       COALESCE(to_char(ends_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), 'open'), ', ' ORDER BY subscription_id, starts_at)
	         FROM billing_intervals WHERE right(subscription_id, 2) <> '_a'`
	before := "sub_closed 03-10 00:00-open, sub_ended 04-10 00:00-04-10 15:00, sub_ended 04-10 15:00-04-10 18:00, sub_gap 04-10 00:00-open, " +
		"sub_move 04-10 00:00-open, sub_nostart 04-10 00:00-open, sub_overlap 04-10 00:00-open, sub_plain 04-10 00:00-open"
	if got := onePlanScalar[string](t, db, rows); got != before {
		t.Fatalf("rows as seeded: %s", got)
	}

	usageQuery := noteBlock(t, "00311", "**Before you upgrade, run the query below,**")
	usageLost := func() string {
		t.Helper()
		return deref(onePlanScalar[*string](t, db, `SELECT string_agg(id || ' ' || meter || ' ' || COALESCE(labels->>'model', '-') || ' after ' ||
			COALESCE(trim_scale(after_other_end)::text, '-') || ' before ' || COALESCE(trim_scale(before_other_end)::text, '-'), ', ' ORDER BY id, labels::text) FROM (`+usageQuery+`) n`))
	}
	if got, want := usageLost(), "sub_gap Calls b after 5 before -, sub_gap Calls - after - before 10, sub_move Calls - after - before 10"; got != want {
		t.Errorf("the note's usage query lists %q, want %q", got, want)
	}

	stopQuery := noteBlock(t, "00311", "Run this\nquery on v0.14.0 too:")
	stoppers := func() string {
		return deref(onePlanScalar[*string](t, db, `SELECT string_agg(id || ' ' || other_id, ', ' ORDER BY id) FROM (`+stopQuery+`) n`))
	}
	if got, want := stoppers(), "sub_nostart sub_nostart_a, sub_overlap sub_overlap_a"; got != want {
		t.Errorf("the note's stop query lists %q, want %q", got, want)
	}
	err := up(ctx, dsn, migrationFiles())
	if err == nil {
		t.Fatal("Up ran, want it stopped by sub_overlap and sub_nostart")
	}
	for _, w := range []string{
		"\n  account ten_u, live mode: customer nostart (cus_nostart): subscription nostart (sub_nostart), started unknown, and subscription nostart-a (sub_nostart_a), billed to 2026-04-10 14:13:00+00",
		"\n  account ten_u, live mode: customer overlap (cus_overlap): subscription overlap (sub_overlap), started 2026-04-10 14:13:00+00, and subscription overlap-a (sub_overlap_a), billed to 2026-04-10 15:00:00+00",
		"docs/upgrades.md#migration-00311-usage-counts-from-the-plans-start",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("Up's error does not hold %q:\n%v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 2 {
		t.Errorf("%d subscriptions named, want 2:\n%v", n, err)
	}
	if columnExists(t, db, "billing_intervals", "starts_at_before_00311") || onePlanScalar[string](t, db, rows) != before {
		t.Error("the stopped upgrade changed the table")
	}

	// Both periods are invoiced: the other subscriptions' ends are in billed time.
	execBypass(t, db, `UPDATE subscriptions SET current_billing_period_start = '2026-05-01Z', current_billing_period_end = '2026-06-01Z' WHERE id IN ('sub_overlap', 'sub_nostart')`)
	if got := stoppers(); got != "" {
		t.Errorf("the note's stop query lists %q after the periods closed, want none", got)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up with no time billed twice: %v", err)
	}
	after := "sub_closed 03-10 16:04-open, sub_ended 04-10 15:00-04-10 15:00, sub_ended 04-10 16:04-04-10 18:00, sub_gap 04-10 16:04-open, " +
		"sub_move 04-10 14:13-open, sub_nostart 04-10 00:00-open, sub_overlap 04-10 00:00-open, sub_plain 04-10 00:00-open"
	if got := onePlanScalar[string](t, db, rows); got != after {
		t.Errorf("rows after the Up:\n%s\nwant\n%s", got, after)
	}
	if got := onePlanScalar[string](t, db, `SELECT string_agg(subscription_id, ', ' ORDER BY subscription_id) FROM billing_intervals WHERE right(subscription_id, 2) = '_a' AND starts_at_before_00311 IS NULL`); got != "sub_closed_a, sub_ended_a, sub_gap_a, sub_move_a, sub_nostart_a, sub_overlap_a" {
		t.Errorf("rows of the subscriptions that ended first, not moved: %s", got)
	}
	if got := usageLost(); got != "" {
		t.Errorf("the note's usage query lists %q after the Up, want none", got)
	}

	if _, err := down(ctx, dsn, migrationFiles(), usageFromPlanStartVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanScalar[string](t, db, rows); got != before || columnExists(t, db, "billing_intervals", "starts_at_before_00311") {
		t.Errorf("after the Down: rows %s and the column there: %v; want the rows as seeded and no column", got, columnExists(t, db, "billing_intervals", "starts_at_before_00311"))
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
