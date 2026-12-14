package migrate

import (
	"context"
	"os"
	"strings"
	"testing"
)

// onePlanPerPeriodVersion is 00312_one_plan_per_period.sql.
const onePlanPerPeriodVersion = 312

// onePlanPerPeriodFrom is the last migration of v0.14.0, the release an
// install runs the note's query on.
const onePlanPerPeriodFrom = 307

// The upgrade stops, changing nothing, while a subscription would be billed
// another way on its one plan: an active one whose April, not invoiced yet,
// holds a row on another plan (a change in the period, and one at its end)
// or a row an earlier release split off on the same plan; or a canceled one
// whose row is still open. A test-mode change stops it too. Three shapes
// pass: a two-plan history that ended
// before the period, a first row 00311 moved to started_at, and a canceled
// subscription's ended row on another plan. The rows are seeded on v0.14.0's
// schema, where the note's query lists the same rows as the error. Once
// April is invoiced and the note's statement has ended the canceled row, the
// upgrade runs; Down changes nothing.
func TestOnePlanPerPeriod_RefusesWhatTheOnePlanReadingWouldBillAnotherWay(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_one_plan_per_period")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, onePlanPerPeriodFrom+1)); err != nil {
		t.Fatalf("Up to v0.14.0: %v", err)
	}
	// April is the period not invoiced yet. moved's first row starts at
	// 00:00, as v0.14.0 wrote it, and moved_before ended at 12:00 that day,
	// so 00311 moves the row to moved's start.
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_o', 'One plan', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name)
 SELECT 'cus_' || c, 'ten_o', c, c FROM unnest(ARRAY['change', 'atend', 'split', 'open', 'history', 'moved', 'ended']) c;
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_o', 'a', 'A', 'USD'), ('pln_b', 'ten_o', 'b', 'B', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_change', 'ten_o', 'change', 'S', 'cus_change', 'active', 'pln_b', NULL, '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', '2026-05-01Z'),
 ('sub_atend', 'ten_o', 'atend', 'S', 'cus_atend', 'active', 'pln_b', NULL, '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', '2026-05-01Z'),
 ('sub_split', 'ten_o', 'split', 'S', 'cus_split', 'active', 'pln_a', NULL, '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', '2026-05-01Z'),
 ('sub_open', 'ten_o', 'open', 'S', 'cus_open', 'canceled', 'pln_a', '2026-03-20Z', '2026-03-01Z', '2026-03-01Z', '2026-04-01Z', NULL),
 ('sub_history', 'ten_o', 'history', 'S', 'cus_history', 'active', 'pln_b', NULL, '2026-01-01Z', '2026-04-01Z', '2026-05-01Z', '2026-05-01Z'),
 ('sub_moved', 'ten_o', 'moved', 'S', 'cus_moved', 'active', 'pln_a', NULL, '2026-04-10 14:13Z', '2026-04-10Z', '2026-05-01Z', '2026-05-01Z'),
 ('sub_moved_before', 'ten_o', 'moved-before', 'S', 'cus_moved', 'canceled', 'pln_b', '2026-04-10 12:00Z', '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', NULL),
 ('sub_ended', 'ten_o', 'ended', 'S', 'cus_ended', 'canceled', 'pln_b', '2026-04-20Z', '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', NULL);
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_o', 'sub_change', 'pln_a', '2026-03-01Z', '2026-04-10Z', 'create'),
 ('ten_o', 'sub_change', 'pln_b', '2026-04-10Z', NULL, 'plan'),
 ('ten_o', 'sub_atend', 'pln_a', '2026-03-01Z', '2026-05-01Z', 'create'),
 ('ten_o', 'sub_atend', 'pln_b', '2026-05-01Z', NULL, 'plan'),
 ('ten_o', 'sub_split', 'pln_a', '2026-03-01Z', '2026-04-10Z', 'create'),
 ('ten_o', 'sub_split', 'pln_a', '2026-04-10Z', NULL, 'item'),
 ('ten_o', 'sub_open', 'pln_a', '2026-03-01Z', NULL, 'create'),
 ('ten_o', 'sub_history', 'pln_a', '2026-01-01Z', '2026-02-10Z', 'create'),
 ('ten_o', 'sub_history', 'pln_b', '2026-02-10Z', NULL, 'plan'),
 ('ten_o', 'sub_moved', 'pln_a', '2026-04-10Z', NULL, 'create'),
 ('ten_o', 'sub_moved_before', 'pln_b', '2026-03-01Z', '2026-04-10 12:00Z', 'create'),
 ('ten_o', 'sub_ended', 'pln_a', '2026-03-01Z', '2026-04-05Z', 'create'),
 ('ten_o', 'sub_ended', 'pln_b', '2026-04-05Z', '2026-04-20Z', 'plan');

SELECT set_config('app.livemode', 'off', true);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_test', 'ten_o', 'test', 'test');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_test', 'ten_o', 'test', 'S', 'cus_test', 'active', 'pln_b', '2026-03-01Z', '2026-04-01Z', '2026-05-01Z', '2026-05-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_o', 'sub_test', 'pln_a', '2026-03-01Z', '2026-04-10Z', 'create'),
 ('ten_o', 'sub_test', 'pln_b', '2026-04-10Z', NULL, 'plan');`)

	query := noteBlock(t, "00312", "**Before you upgrade, run the query below,**")
	listed := func() string {
		t.Helper()
		return deref(onePlanScalar[*string](t, db, `SELECT string_agg(id || ' ' || plan_id || ' ' || what, ', ' ORDER BY id, starts_at) FROM (`+query+`) n`))
	}
	want := "sub_atend pln_a unbilled time has another row, sub_atend pln_b unbilled time has another row, " +
		"sub_change pln_a unbilled time has another row, sub_change pln_b unbilled time has another row, " +
		"sub_open pln_a canceled with an open row, sub_split pln_a unbilled time has another row, " +
		"sub_test pln_a unbilled time has another row, sub_test pln_b unbilled time has another row"
	if got := listed(); got != want {
		t.Errorf("on v0.14.0, the note's query lists\n%s\nwant\n%s", got, want)
	}

	if err := up(ctx, dsn, filesBefore(t, onePlanPerPeriodVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	if got := onePlanScalar[string](t, db, `SELECT starts_at::text FROM billing_intervals WHERE subscription_id = 'sub_moved'`); got != "2026-04-10 14:13:00+00" {
		t.Fatalf("00311 left moved's first row at %s, want its start", got)
	}
	if got := listed(); got != want {
		t.Errorf("after 00311, the note's query lists\n%s\nwant\n%s", got, want)
	}

	rows := `SELECT string_agg(subscription_id || ' ' || plan_id || ' ' || to_char(starts_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI') || '-' ||
	                       COALESCE(to_char(ends_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), 'open'), ', ' ORDER BY subscription_id, starts_at)
	         FROM billing_intervals`
	seeded := onePlanScalar[string](t, db, rows)

	err := up(ctx, dsn, migrationFiles())
	if err == nil {
		t.Fatal("Up ran, want it stopped")
	}
	for _, w := range []string{
		"migration 00312 reads each subscription's billing intervals as one plan's", // as the note quotes it
		"\n  account ten_o, live mode: customer atend (cus_atend): subscription atend (sub_atend), billing interval on plan pln_a from 2026-03-01 00:00:00+00 to 2026-05-01 00:00:00+00: the time not invoiced yet has a row on another plan",
		"\n  account ten_o, live mode: customer atend (cus_atend): subscription atend (sub_atend), billing interval on plan pln_b from 2026-05-01 00:00:00+00 to open: a row starts inside the time not invoiced yet",
		"\n  account ten_o, live mode: customer change (cus_change): subscription change (sub_change), billing interval on plan pln_a from 2026-03-01 00:00:00+00 to 2026-04-10 00:00:00+00: the time not invoiced yet has a row on another plan",
		"\n  account ten_o, live mode: customer change (cus_change): subscription change (sub_change), billing interval on plan pln_b from 2026-04-10 00:00:00+00 to open: a row starts inside the time not invoiced yet",
		"\n  account ten_o, live mode: customer open (cus_open): subscription open (sub_open), billing interval on plan pln_a from 2026-03-01 00:00:00+00 to open: the subscription is canceled and this row is still open",
		"\n  account ten_o, live mode: customer split (cus_split): subscription split (sub_split), billing interval on plan pln_a from 2026-04-10 00:00:00+00 to open: a row starts inside the time not invoiced yet: an earlier release split the subscription there",
		"\n  account ten_o, test mode: customer test (cus_test): subscription test (sub_test), billing interval on plan pln_a from 2026-03-01 00:00:00+00 to 2026-04-10 00:00:00+00: the time not invoiced yet has a row on another plan",
		"docs/upgrades.md#migration-00312-a-subscription-is-billed-on-its-one-plan",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("Up's error does not hold %q:\n%v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 8 {
		t.Errorf("%d billing intervals named, want 8:\n%v", n, err)
	}
	if got := onePlanScalar[string](t, db, rows); got != seeded {
		t.Errorf("the stopped upgrade changed the rows:\n%s\nwant\n%s", got, seeded)
	}

	// The note's statement ends the canceled row where a cancel would, and
	// April's invoice moves the active ones on to May.
	execBypass(t, db, noteStatement(t, "00312", "time does not clear it"))
	if got := onePlanScalar[string](t, db, `SELECT ends_at::text FROM billing_intervals WHERE subscription_id = 'sub_open'`); got != "2026-03-20 00:00:00+00" {
		t.Errorf("the canceled row ends at %s after the statement, want its cancel", got)
	}
	execBypass(t, db, `UPDATE subscriptions SET current_billing_period_start = '2026-05-01Z', current_billing_period_end = '2026-06-01Z'
	                   WHERE id IN ('sub_change', 'sub_atend', 'sub_split', 'sub_test')`)
	if got := listed(); got != "" {
		t.Errorf("the note's query lists %q after April was invoiced, want none", got)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up with nothing to refuse: %v", err)
	}
	if _, err := down(ctx, dsn, migrationFiles(), onePlanPerPeriodVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

// noteStatement returns the SQL block after the text `after` in a
// migration's section of docs/upgrades.md, a block indented in a list item,
// with the indent and the bypass line taken off.
func noteStatement(t *testing.T, migration, after string) string {
	t.Helper()
	page, err := os.ReadFile("../../../docs/upgrades.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "### Migration "+migration)
	section, _, _ = strings.Cut(section, "\n### ")
	_, rest, _ := strings.Cut(section, after)
	_, rest, _ = strings.Cut(rest, "```sql\n")
	block, _, ends := strings.Cut(rest, "```")
	var lines []string
	for _, l := range strings.Split(block, "\n") {
		lines = append(lines, strings.TrimPrefix(l, "  "))
	}
	sql, ok := strings.CutPrefix(strings.Join(lines, "\n"), "SET app.bypass_rls = 'on';\n")
	if !ok || !ends {
		t.Fatalf("docs/upgrades.md, Migration %s: no statement block starting with the bypass after %q", migration, after)
	}
	return sql
}
