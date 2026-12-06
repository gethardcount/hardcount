package migrate

import (
	"context"
	"database/sql"
	"testing"
)

// cardLinksVersion is 00274_drop_card_update_links.sql.
const cardLinksVersion = 274

// cardLinksSeed has three email rows in live mode and one in test mode:
//   - emob_queued and emob_queued_test, card-update emails still queued;
//   - emob_sent, a card-update email already sent;
//   - emob_invoice, a queued invoice email.
//
// It is raw SQL: this release has no code that writes a card-update email.
const cardLinksSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_c', 'Cards', 'active');
INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, effective_at) VALUES
 ('emob_queued', 'ten_c', 'payment_setup_request', '{"to":"a@c.test","trigger":"finalize_no_pm","update_url":"https://c.test/u?token=hc_pt_1"}', 'pending', now()),
 ('emob_sent', 'ten_c', 'payment_setup_request', '{"to":"a@c.test","trigger":"operator_resend"}', 'dispatched', now()),
 ('emob_invoice', 'ten_c', 'invoice', '{"to":"a@c.test"}', 'pending', now());
SELECT set_config('app.livemode', 'off', true);
INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, effective_at) VALUES
 ('emob_queued_test', 'ten_c', 'payment_setup_request', '{"to":"a@c.test","trigger":"finalize_no_pm","update_url":"https://c.test/u?token=hc_pt_2"}', 'pending', now());`

// The upgrade ends each queued card-update email failed, in both modes,
// without its link but with the trigger its activity line reads. A sent one
// and an invoice email are left as they were. The token table and the old
// stamp go. Down brings them back empty, the emails stay failed, and Up runs
// again.
func TestDropCardUpdateLinks_EndsQueuedEmails(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_card_update_links")
	ctx := context.Background()
	files := filesBefore(t, cardLinksVersion+1)
	if err := up(ctx, dsn, filesBefore(t, cardLinksVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, cardLinksSeed)

	want := map[string]string{
		"emob_queued":      "failed, no link, trigger kept",
		"emob_queued_test": "failed, no link, trigger kept",
		"emob_sent":        "dispatched",
		"emob_invoice":     "pending",
	}
	check := func(when string) {
		t.Helper()
		got := map[string]string{}
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT id, CASE
				WHEN status = 'failed' AND last_error <> '' AND NOT payload ? 'update_url' AND payload->>'trigger' = 'finalize_no_pm'
				THEN 'failed, no link, trigger kept' ELSE status END FROM email_outbox`)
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
		for id, w := range want {
			if got[id] != w {
				t.Errorf("%s: %s is %q, want %q", when, id, got[id], w)
			}
		}
	}

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	check("after Up")
	if tableExists(t, db, "public.payment_update_tokens") || columnExists(t, db, "invoices", "no_pm_notified_at") {
		t.Error("the token table or no_pm_notified_at is still there")
	}
	if _, err := down(ctx, dsn, files, cardLinksVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	check("after Down")
	if !tableExists(t, db, "public.payment_update_tokens") || !columnExists(t, db, "invoices", "no_pm_notified_at") {
		t.Error("Down did not bring back the token table and no_pm_notified_at")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Up again")
}

// An invoice whose card-update email went out is stamped as emailed at that
// time, so the collector does not email it again after the upgrade. One
// already stamped keeps its own time, and one never emailed stays unstamped.
func TestDropCardUpdateLinks_KeepsTheEmailedStamp(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_card_update_stamp")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, cardLinksVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_s', 'Stamps', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_s', 'ten_s', 's', 'S');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_period_start, billing_period_end, no_pm_notified_at, invoice_emailed_at) VALUES
 ('inv_linked', 'ten_s', 'cus_s', 'INV-1', '2026-10-01Z', '2026-11-01Z', '2026-11-01 10:00Z', NULL),
 ('inv_both', 'ten_s', 'cus_s', 'INV-2', '2026-10-01Z', '2026-11-01Z', '2026-11-01 10:00Z', '2026-11-02 10:00Z'),
 ('inv_never', 'ten_s', 'cus_s', 'INV-3', '2026-10-01Z', '2026-11-01Z', NULL, NULL);`)
	if err := up(ctx, dsn, filesBefore(t, cardLinksVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}
	want := map[string]string{"inv_linked": "2026-11-01 10:00", "inv_both": "2026-11-02 10:00", "inv_never": "none"}
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, COALESCE(to_char(invoice_emailed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI'), 'none') FROM invoices`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, at string
			if err := rows.Scan(&id, &at); err != nil {
				return err
			}
			if at != want[id] {
				t.Errorf("%s: invoice_emailed_at %s, want %s", id, at, want[id])
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
}
