package migrate

import (
	"context"
	"testing"
)

// bounceVersion is 00275_drop_bounce_tracking.sql.
const bounceVersion = 275

// bounceSeed has a bounced customer and five webhook endpoints: one that
// listed only the bounce events, one with only customer.*, one that mixed a
// bounce event with another, one with every event, and one without them.
const bounceSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_b', 'Bounces', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name, email_bidx, email_status, email_last_bounced_at, email_bounce_reason)
VALUES ('cus_b', 'ten_b', 'b1', 'B', 'abc', 'bounced', now(), '550 no such user');
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_only', 'ten_b', 'https://a.test/h', '["customer.email_bounced", "customer.email_complained"]', 'x', 'abcd'),
 ('whe_prefix', 'ten_b', 'https://e.test/h', '["customer.*"]', 'x', 'abcd'),
 ('whe_mixed', 'ten_b', 'https://b.test/h', '["customer.email_bounced", "invoice.paid"]', 'x', 'abcd'),
 ('whe_all', 'ten_b', 'https://c.test/h', '["*"]', 'x', 'abcd'),
 ('whe_other', 'ten_b', 'https://d.test/h', '["subscription.canceled"]', 'x', 'abcd');`

// The upgrade strips the bounce events and customer.* from each endpoint and
// switches off one left with none; the others are left as they were. The
// customer and outbox columns go. Down brings the columns back and Up runs
// again.
func TestDropBounceTracking_StripsEndpointEvents(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_bounce_tracking")
	ctx := context.Background()
	files := filesBefore(t, bounceVersion+1)
	if err := up(ctx, dsn, filesBefore(t, bounceVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, bounceSeed)

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	want := map[string]string{
		"whe_only":   "[] off",
		"whe_prefix": "[] off",
		"whe_mixed":  `["invoice.paid"] active`,
		"whe_all":    `["*"] active`,
		"whe_other":  `["subscription.canceled"] active`,
	}
	got := endpointStates(t, db)
	for id, w := range want {
		if got[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, got[id], w)
		}
	}
	dropped := [][2]string{
		{"customers", "email_bidx"}, {"customers", "email_status"}, {"customers", "email_last_bounced_at"},
		{"customers", "email_bounce_reason"}, {"email_outbox", "delivery_state"},
	}
	for _, c := range dropped {
		if columnExists(t, db, c[0], c[1]) {
			t.Errorf("%s.%s is still there", c[0], c[1])
		}
	}

	if _, err := down(ctx, dsn, files, bounceVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	for _, c := range dropped {
		if !columnExists(t, db, c[0], c[1]) {
			t.Errorf("Down did not bring back %s.%s", c[0], c[1])
		}
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
