package migrate

import (
	"context"
	"net/url"
	"testing"
)

// The upgrade turns the review reason exceeds_card_refundable into
// exceeds_creditable, on a dismissed refund too, and leaves every other
// reason. The migrations run as the app's role, which row-level security
// applies to: without the bypass they would change no row.
func TestRefundExceedsCardRefundableIsExceedsCreditable(t *testing.T) {
	const name, version = "hardcount_test_refund_reason_mig", 321
	adminDSN, db := scratchDB(t, name)
	mustExec(t, db, `ALTER DATABASE `+name+` OWNER TO hardcount_test_app`)
	mustExec(t, db, `ALTER SCHEMA public OWNER TO hardcount_test_app`)
	// The direct address: PgBouncer does not know a scratch database.
	appURL, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	appURL.User = url.UserPassword("hardcount_test_app", "hardcount_test_app")
	dsn, ctx := appURL.String(), context.Background()
	if err := up(ctx, dsn, filesBefore(t, version)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_r', 'Refunds', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_r', 'ten_r', 'r', 'R');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, status, payment_status, currency, billing_period_start, billing_period_end)
 VALUES ('inv_r', 'ten_r', 'cus_r', 'R-1', 'paid', 'succeeded', 'USD', '2026-11-01Z', '2026-12-01Z');
INSERT INTO invoice_stripe_refunds (tenant_id, invoice_id, stripe_refund_id, stripe_payment_intent_id, amount_cents, currency, status,
                                    outcome, review_reason, dismissed_at, refund_created_at, first_event_at, last_event_at, last_stripe_event_id)
SELECT 'ten_r', 'inv_r', re, 'pi_r', 100, 'USD', 'succeeded', outcome, reason,
       CASE WHEN outcome = 'dismissed' THEN now() END, now(), now(), now(), 'evt_' || re
  FROM (VALUES ('re_1', 'needs_review', 'exceeds_card_refundable'), ('re_2', 'dismissed', 'exceeds_card_refundable'),
               ('re_3', 'needs_review', 'seen_late')) AS v(re, outcome, reason);`)

	if err := up(ctx, dsn, filesBefore(t, version+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}
	got := onePlanScalar[string](t, db, `SELECT string_agg(concat_ws(' ', stripe_refund_id, outcome, review_reason), '; ' ORDER BY stripe_refund_id) FROM invoice_stripe_refunds`)
	if want := "re_1 needs_review exceeds_creditable; re_2 dismissed exceeds_creditable; re_3 needs_review seen_late"; got != want {
		t.Errorf("after Up:\n%s\nwant:\n%s", got, want)
	}
}
