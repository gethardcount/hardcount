package migrate

import (
	"context"
	"testing"
)

// creditRevokedVersion is 00327_credit_a_refund_removes_is_revoked.sql.
const creditRevokedVersion = 327

// The upgrade renames the credit a refund removes to "revoked" in every
// place that is read again: the two columns, the ledger entry's reason, an
// endpoint's list, a stored event sent or waiting, and a waiting email. Text
// that only looks like an old key, and every other event, stays. Down puts
// back v0.15.0's names, and Up runs again.
func TestCreditRevokedNames(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_credit_revoked_names")
	ctx := context.Background()
	files := filesBefore(t, creditRevokedVersion+1)
	if err := up(ctx, dsn, filesBefore(t, creditRevokedVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_r', 'Revoked', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_r', 'ten_r', 'rae', 'Rae');
INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type, currency, amount_cents, balance_after, consumed_cents, cn_retired_cents, grant_kind, description, metadata) VALUES
 ('ccl_grant', 'ten_r', 'cus_r', 'grant', 'USD', 10000, 10000, 6000, 6000, 'commit', 'Bought', '{}'),
 ('ccl_back', 'ten_r', 'cus_r', 'adjustment', 'USD', -6000, 4000, 0, 0, NULL, 'Taken back by credit note CN-1', '{"reason": "commit_refund_retire", "grant_id": "ccl_grant"}'),
 ('ccl_deduct', 'ten_r', 'cus_r', 'adjustment', 'USD', -100, 3900, 0, 0, NULL, 'Goodwill', '{"reason": "other"}');
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_named', 'ten_r', 'https://a.test/h', '["invoice.paid", "credit.commit_retired", "payment.failed"]', 'x', 'abcd'),
 ('whe_family', 'ten_r', 'https://b.test/h', '["credit.*"]', 'x', 'abcd');
INSERT INTO webhook_outbox (id, tenant_id, event_type, payload) VALUES
 ('whob_v15', 'ten_r', 'credit.commit_retired', '{"credit_balance": {"total_retired": 6000}, "retired_cents": 6000}'),
 ('whob_note', 'ten_r', 'credit.balance_low', '{"credit_balance": {"total_taken_back": 5}, "note": "\"retired_cents\": 1"}'),
 ('whob_other', 'ten_r', 'invoice.paid', '{"retired_cents": 1}');
INSERT INTO webhook_events (id, tenant_id, event_type, payload) VALUES
 ('whevt_sent', 'ten_r', 'credit.commit_retired', '{"credit_balance": {"total_taken_back": 6000}, "retired_cents": 6000}');
INSERT INTO email_outbox (id, tenant_id, email_type, payload, effective_at) VALUES
 ('emob_note', 'ten_r', 'credit_note', '{"to": "a@b.test", "credit_taken_back_cents": 6000}', now()),
 ('emob_plain', 'ten_r', 'credit_note', '{"to": "a@b.test"}', now());`)

	check := func(when string, want map[string]string) {
		t.Helper()
		for query, w := range want {
			if got := onePlanScalar[string](t, db, query); got != w {
				t.Errorf("%s: %s\n got %s\nwant %s", when, query, got, w)
			}
		}
	}
	renamed := map[string]string{
		`SELECT revoked_cents::text FROM customer_credit_ledger WHERE id = 'ccl_grant'`:                                                          "6000",
		`SELECT count(*)::text FROM information_schema.columns WHERE column_name = 'revoked_credit_cents' AND table_name = 'credit_notes'`:       "1",
		`SELECT description || ' ' || (metadata->>'reason') || ' ' || (metadata->>'grant_id') FROM customer_credit_ledger WHERE id = 'ccl_back'`: "Taken back by credit note CN-1 credit_revoked ccl_grant",
		`SELECT metadata->>'reason' FROM customer_credit_ledger WHERE id = 'ccl_deduct'`:                                                         "other",
		`SELECT events::text FROM webhook_endpoints WHERE id = 'whe_named'`:                                                                      `["invoice.paid", "credit.revoked", "payment.failed"]`,
		`SELECT events::text FROM webhook_endpoints WHERE id = 'whe_family'`:                                                                     `["credit.*"]`,
		`SELECT event_type || ' ' || payload::text FROM webhook_outbox WHERE id = 'whob_v15'`:                                                    `credit.revoked {"revoked_cents": 6000, "credit_balance": {"total_revoked": 6000}}`,
		`SELECT event_type || ' ' || payload::text FROM webhook_outbox WHERE id = 'whob_note'`:                                                   `credit.balance_low {"note": "\"retired_cents\": 1", "credit_balance": {"total_revoked": 5}}`,
		`SELECT event_type || ' ' || payload::text FROM webhook_outbox WHERE id = 'whob_other'`:                                                  `invoice.paid {"retired_cents": 1}`,
		`SELECT event_type || ' ' || payload::text FROM webhook_events WHERE id = 'whevt_sent'`:                                                  `credit.revoked {"revoked_cents": 6000, "credit_balance": {"total_revoked": 6000}}`,
		`SELECT payload::text FROM email_outbox WHERE id = 'emob_note'`:                                                                          `{"to": "a@b.test", "revoked_credit_cents": 6000}`,
		`SELECT payload::text FROM email_outbox WHERE id = 'emob_plain'`:                                                                         `{"to": "a@b.test"}`,
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	check("after Up", renamed)

	if _, err := down(ctx, dsn, files, creditRevokedVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	check("after Down", map[string]string{
		`SELECT cn_retired_cents::text FROM customer_credit_ledger WHERE id = 'ccl_grant'`:      "6000",
		`SELECT metadata->>'reason' FROM customer_credit_ledger WHERE id = 'ccl_back'`:          "commit_refund_retire",
		`SELECT events::text FROM webhook_endpoints WHERE id = 'whe_named'`:                     `["invoice.paid", "credit.commit_retired", "payment.failed"]`,
		`SELECT event_type || ' ' || payload::text FROM webhook_events WHERE id = 'whevt_sent'`: `credit.commit_retired {"retired_cents": 6000, "credit_balance": {"total_retired": 6000}}`,
		`SELECT payload::text FROM email_outbox WHERE id = 'emob_note'`:                         `{"to": "a@b.test", "credit_taken_back_cents": 6000}`,
	})
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Up again", renamed)
}
