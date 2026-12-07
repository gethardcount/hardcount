package migrate

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
)

// dunningVersion is 00278_drop_dunning.sql.
const dunningVersion = 278

// dunningSeed has a policy, an active run on one invoice and a resolved run
// on another, each with an event; a queued reminder, a queued final notice,
// a sent reminder and a queued invoice email; and four webhook endpoints:
// one that listed only dunning events, one with dunning.*, one that mixed a
// dunning event with another, and one with every event.
const dunningSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_d', 'Dunning', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_d', 'ten_d', 'd', 'D');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_period_start, billing_period_end) VALUES
 ('inv_active', 'ten_d', 'cus_d', 'INV-1', '2026-10-01Z', '2026-11-01Z'),
 ('inv_resolved', 'ten_d', 'cus_d', 'INV-2', '2026-10-01Z', '2026-11-01Z');
INSERT INTO dunning_policies (tenant_id, retry_days, final_subscription_action) VALUES ('ten_d', '[3, 5]', 'cancel');
INSERT INTO invoice_dunning_runs (id, tenant_id, invoice_id, customer_id, state, attempt_count, next_action_at) VALUES
 ('run_active', 'ten_d', 'inv_active', 'cus_d', 'active', 1, now() + interval '2 days');
INSERT INTO invoice_dunning_runs (id, tenant_id, invoice_id, customer_id, state, resolution, resolved_at) VALUES
 ('run_resolved', 'ten_d', 'inv_resolved', 'cus_d', 'resolved', 'payment_recovered', now());
INSERT INTO invoice_dunning_events (run_id, tenant_id, invoice_id, event_type, state) VALUES
 ('run_active', 'ten_d', 'inv_active', 'dunning_started', 'active'),
 ('run_resolved', 'ten_d', 'inv_resolved', 'resolved', 'resolved');
INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, effective_at) VALUES
 ('emob_warning', 'ten_d', 'dunning_warning', '{"to":"a@d.test"}', 'pending', now()),
 ('emob_final', 'ten_d', 'dunning_escalation', '{"to":"a@d.test"}', 'pending', now()),
 ('emob_sent', 'ten_d', 'dunning_warning', '{"to":"a@d.test"}', 'dispatched', now()),
 ('emob_invoice', 'ten_d', 'invoice', '{"to":"a@d.test"}', 'pending', now());
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_only', 'ten_d', 'https://a.test/h', '["dunning.started", "dunning.resolved"]', 'x', 'abcd'),
 ('whe_prefix', 'ten_d', 'https://b.test/h', '["dunning.*"]', 'x', 'abcd'),
 ('whe_mixed', 'ten_d', 'https://c.test/h', '["dunning.escalated", "invoice.paid"]', 'x', 'abcd'),
 ('whe_all', 'ten_d', 'https://d.test/h', '["*"]', 'x', 'abcd');`

// The upgrade note's queries list what the upgrade changes: the invoice
// still being retried, and the endpoints that name a dunning event. The
// upgrade ends the queued reminders failed and leaves the sent one and the
// invoice email; strips the dunning events from each endpoint and switches
// off one left with none; and drops the tables and the job's lease, whose
// role the CHECK then refuses. Down brings the tables and the lease back and
// Up runs again.
func TestDropDunning_EndsRetriesAndTheirTraces(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_drop_dunning")
	ctx := context.Background()
	files := filesBefore(t, dunningVersion+1)
	if err := up(ctx, dsn, filesBefore(t, dunningVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, dunningSeed)

	runs, endpoints := dunningNoteQueries(t)
	if got := onePlanScalar[string](t, db, `SELECT string_agg(invoice_id, ' ' ORDER BY invoice_id) FROM (`+runs+`) n`); got != "inv_active" {
		t.Errorf("the note's run query lists %q, want inv_active", got)
	}
	if got := onePlanScalar[string](t, db, `SELECT string_agg(id, ' ' ORDER BY id) FROM (`+endpoints+`) n`); got != "whe_mixed whe_only whe_prefix" {
		t.Errorf("the note's endpoint query lists %q, want whe_mixed whe_only whe_prefix", got)
	}

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	wantEmails := map[string]string{
		"emob_warning": "failed", "emob_final": "failed",
		"emob_sent": "dispatched", "emob_invoice": "pending",
	}
	gotEmails := map[string]string{}
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, CASE WHEN status = 'failed' AND last_error <> '' THEN 'failed' ELSE status END FROM email_outbox`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state string
			if err := rows.Scan(&id, &state); err != nil {
				return err
			}
			gotEmails[id] = state
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	for id, w := range wantEmails {
		if gotEmails[id] != w {
			t.Errorf("email %s: %s, want %s", id, gotEmails[id], w)
		}
	}
	wantEndpoints := map[string]string{
		"whe_only":   "[] off",
		"whe_prefix": "[] off",
		"whe_mixed":  `["invoice.paid"] active`,
		"whe_all":    `["*"] active`,
	}
	gotEndpoints := endpointStates(t, db)
	for id, w := range wantEndpoints {
		if gotEndpoints[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, gotEndpoints[id], w)
		}
	}
	tables := []string{"public.dunning_policies", "public.invoice_dunning_runs", "public.invoice_dunning_events"}
	for _, tbl := range tables {
		if tableExists(t, db, tbl) {
			t.Errorf("%s is still there", tbl)
		}
	}
	if _, err := db.Exec(`INSERT INTO leader_leases (role, holder_token) VALUES ('dunning', 1)`); err == nil {
		t.Error("leader_leases took a dunning row after the upgrade")
	}

	if _, err := down(ctx, dsn, files, dunningVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	for _, tbl := range tables {
		if !tableExists(t, db, tbl) {
			t.Errorf("Down did not bring back %s", tbl)
		}
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

// dunningNoteQueries returns the two queries of the 00278 upgrade note, each
// without its SET line and its semicolon: the invoices still being retried,
// then the endpoints the upgrade changes.
func dunningNoteQueries(t *testing.T) (runs, endpoints string) {
	t.Helper()
	page, err := os.ReadFile("../../../docs/upgrades.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(page), "### Migration 00278")
	section, _, _ = strings.Cut(section, "\n### ")
	var queries []string
	for _, block := range strings.Split(section, "```sql\n")[1:] {
		block = strings.TrimLeft(strings.ReplaceAll(block, "\n  ", "\n"), " ")
		q, ok := strings.CutPrefix(block, "SET app.bypass_rls = 'on';\n")
		q, _, ends := strings.Cut(q, ";\n")
		if !ok || !ends {
			t.Fatalf("docs/upgrades.md, Migration 00278: a query does not start with the bypass and end with a semicolon")
		}
		queries = append(queries, q)
	}
	if !found || len(queries) != 2 {
		t.Fatalf("docs/upgrades.md, Migration 00278: %d queries, want 2", len(queries))
	}
	return queries[0], queries[1]
}
