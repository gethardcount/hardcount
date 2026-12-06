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
	exec := func(q string) {
		t.Helper()
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.Exec(q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	endpoints := func() map[string]string {
		t.Helper()
		got := map[string]string{}
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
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
	exec(scheduledPlanChangesSeed)
	before := endpoints()
	query, statement := noteBlocks(t)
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

	err := up(ctx, dsn, migrationFiles())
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
	for id, state := range endpoints() {
		if state != before[id] {
			t.Errorf("the stopped upgrade changed endpoint %s: %s, was %s", id, state, before[id])
		}
	}

	exec(statement)
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up with no change scheduled: %v", err)
	}
	if columnExists(t, db, "subscriptions", "pending_plan_id") || columnExists(t, db, "subscriptions", "pending_plan_effective_at") {
		t.Error("the pending columns are still there")
	}
	got := endpoints()
	for id, w := range map[string]string{
		"whe_only": `[] off`, "whe_prefix": `[] off`, "whe_mixed": `["invoice.paid"] active`,
		"whe_all": before["whe_all"], "whe_other": before["whe_other"],
	} {
		if got[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, got[id], w)
		}
	}

	if _, err := down(ctx, dsn, migrationFiles(), scheduledPlanChangesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "subscriptions", "pending_plan_id") {
		t.Error("Down did not bring the column back")
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

// noteBlocks returns the two SQL blocks of the 00270 upgrade note that start
// with the bypass: the query that lists the subscriptions, and the statement
// for a database where the upgrade already stopped.
func noteBlocks(t *testing.T) (query, statement string) {
	t.Helper()
	page, err := os.ReadFile("../../../docs/upgrades.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(page), "### Migration 00270")
	section, _, _ = strings.Cut(section, "\n### ")
	var blocks []string
	for _, part := range strings.Split(section, "```sql\nSET app.bypass_rls = 'on';\n")[1:] {
		block, _, ends := strings.Cut(part, ";\n```")
		if ends {
			blocks = append(blocks, block)
		}
	}
	if !found || len(blocks) != 2 {
		t.Fatalf("docs/upgrades.md has %d bypass blocks under Migration 00270, want 2", len(blocks))
	}
	return blocks[0], blocks[1]
}
