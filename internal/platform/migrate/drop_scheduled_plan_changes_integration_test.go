package migrate

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
)

// scheduledPlanChangesVersion is 00270_drop_scheduled_plan_changes.sql.
const scheduledPlanChangesVersion = 270

// scheduledPlanChangesSeed has one subscription with a plan change scheduled
// and one without, and five webhook endpoints: one listing only the removed
// events, one listing only their prefix, one listing them and another, one
// listing "*", and one listing another event only. Raw SQL: no release since writes a scheduled change.
const scheduledPlanChangesSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_c', 'Changes', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_1', 'ten_c', 'c1', 'C'), ('cus_2', 'ten_c', 'c2', 'C');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, base_amount_cents, base_bill_timing)
 VALUES ('pln_a', 'ten_c', 'a', 'A', 'USD', 'monthly', 0, 'in_arrears'), ('pln_b', 'ten_c', 'b', 'B', 'USD', 'monthly', 0, 'in_arrears');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, pending_plan_id, pending_plan_effective_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_moving', 'ten_c', 'moving', 'M', 'cus_1', 'active', 'pln_a', 'pln_b', '2026-12-01Z', '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('sub_staying', 'ten_c', 'staying', 'S', 'cus_2', 'active', 'pln_a', NULL, NULL, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z');
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_only', 'ten_c', 'https://a.test/h', '["subscription.pending_change.scheduled", "subscription.pending_change.applied"]', 'x', 'abcd'),
 ('whe_prefix', 'ten_c', 'https://e.test/h', '["subscription.pending_change.*"]', 'x', 'abcd'),
 ('whe_mixed', 'ten_c', 'https://b.test/h', '["subscription.pending_change.canceled", "invoice.paid"]', 'x', 'abcd'),
 ('whe_all', 'ten_c', 'https://c.test/h', '["*"]', 'x', 'abcd'),
 ('whe_other', 'ten_c', 'https://d.test/h', '["subscription.canceled"]', 'x', 'abcd');`

// The upgrade stops while a subscription has a plan change scheduled, names
// it, and changes nothing; the upgrade note's query lists the same one. The
// note's statement for a stopped database clears it, and the upgrade then
// runs: the removed events leave every endpoint's list, an endpoint that
// listed only them is switched off, and the others are as they were. Down
// brings the columns back, and Up runs again.
func TestDropScheduledPlanChanges_StopsWhileAChangeIsScheduled(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_scheduled_plan_changes")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, scheduledPlanChangesVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, scheduledPlanChangesSeed)
	before := endpointStates(t, db)
	query, statement := noteBlocks(t, "00270")
	var listed []string
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT subscription_id FROM (` + query + `) q`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			listed = append(listed, id)
		}
		return rows.Err()
	}); err != nil || len(listed) != 1 || listed[0] != "sub_moving" {
		t.Fatalf("the note's query lists %v (%v), want sub_moving", listed, err)
	}

	err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion))
	if err == nil {
		t.Fatal("the upgrade ran with a plan change scheduled")
	}
	want := "\n  account ten_c, live mode: subscription moving (sub_moving), moving to plan pln_b at 2026-12-01 00:00 UTC"
	if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "staying") ||
		!strings.Contains(err.Error(), "docs/upgrades.md#migration-00270-scheduled-plan-changes-are-removed") {
		t.Errorf("the error does not name only sub_moving and the upgrade note: %v", err)
	}
	if !columnExists(t, db, "subscriptions", "pending_plan_id") {
		t.Error("the stopped upgrade dropped the column")
	}
	for id, state := range endpointStates(t, db) {
		if state != before[id] {
			t.Errorf("the stopped upgrade changed endpoint %s: %s, was %s", id, state, before[id])
		}
	}

	execBypass(t, db, statement)
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("Up with no change scheduled: %v", err)
	}
	if columnExists(t, db, "subscriptions", "pending_plan_id") || columnExists(t, db, "subscriptions", "pending_plan_effective_at") {
		t.Error("the pending columns are still there")
	}
	got := endpointStates(t, db)
	for id, w := range map[string]string{
		"whe_only": `[] off`, "whe_prefix": `[] off`, "whe_mixed": `["invoice.paid"] active`,
		"whe_all": before["whe_all"], "whe_other": before["whe_other"],
	} {
		if got[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, got[id], w)
		}
	}

	if _, err := down(ctx, dsn, filesBefore(t, feesAndCancelsVersion), scheduledPlanChangesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "subscriptions", "pending_plan_id") {
		t.Error("Down did not bring the column back")
	}
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

// noteBlocks returns two SQL blocks of a migration's section in
// docs/upgrades.md, each without its first line (the bypass, which the test's
// transaction already has) and its last semicolon:
//   - query: the block after "Before you upgrade, run this query", which
//     lists the subscriptions the migration refuses;
//   - statement: the block after "If the upgrade already stopped here", for
//     a database where the upgrade stopped.
func noteBlocks(t *testing.T, migration string) (query, statement string) {
	t.Helper()
	return noteBlock(t, migration, "**Before you upgrade, run this query,**"),
		noteBlock(t, migration, "**If the upgrade already stopped here,**")
}

// noteBlock returns the first SQL block after the text `after` in a
// migration's section of docs/upgrades.md, as noteBlocks does.
func noteBlock(t *testing.T, migration, after string) string {
	t.Helper()
	page, err := os.ReadFile("../../../docs/upgrades.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(page), "### Migration "+migration)
	section, _, _ = strings.Cut(section, "\n### ")
	if !found {
		t.Fatalf("docs/upgrades.md has no section Migration %s", migration)
	}
	_, rest, _ := strings.Cut(section, after)
	_, rest, _ = strings.Cut(rest, "```sql\n")
	sql, ok := strings.CutPrefix(rest, "SET app.bypass_rls = 'on';\n")
	sql, _, ends := strings.Cut(sql, ";\n```")
	if !ok || !ends {
		t.Fatalf("docs/upgrades.md, Migration %s: the block after %q does not start with the bypass and end with a semicolon", migration, after)
	}
	return sql
}

// execBypass runs q with row-level security bypassed.
func execBypass(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		_, err := tx.Exec(q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// endpointStates returns each webhook endpoint's event list and whether it
// is active, by id.
func endpointStates(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	got := map[string]string{}
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, events::text || CASE WHEN active THEN ' active' ELSE ' off' END FROM webhook_endpoints`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state string
			if err := rows.Scan(&id, &state); err != nil {
				return err
			}
			got[id] = state
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	return got
}
