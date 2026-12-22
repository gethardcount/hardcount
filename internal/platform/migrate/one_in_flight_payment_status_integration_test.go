package migrate

import (
	"context"
	"net/url"
	"testing"
)

// oneInFlightVersion is 00318_one_in_flight_payment_status.sql.
const oneInFlightVersion = 318

// The upgrade makes a processing invoice unknown and keeps its last update,
// so the reconciler reads its payment on the next run. It takes a failed
// invoice out of the automatic charge's queue, except a usage invoice, which
// waits there for credit. The database then refuses processing. Down allows
// it again and Up runs again. The migrations run as the app's role, which
// row-level security applies to: without the bypass they would change no row.
func TestOneInFlightPaymentStatus(t *testing.T) {
	const name = "hardcount_test_one_in_flight_mig"
	adminDSN, db := scratchDB(t, name)
	mustExec(t, db, `ALTER DATABASE `+name+` OWNER TO hardcount_test_app`)
	mustExec(t, db, `ALTER SCHEMA public OWNER TO hardcount_test_app`)
	// The direct address: PgBouncer does not know a scratch database.
	appURL, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	appURL.User = url.UserPassword("hardcount_test_app", "hardcount_test_app")
	dsn := appURL.String()
	ctx := context.Background()
	files := filesBefore(t, oneInFlightVersion+3)
	if err := up(ctx, dsn, filesBefore(t, oneInFlightVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_f', 'Flight', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_f', 'ten_f', 'f', 'F');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, auto_charge_pending,
                      stripe_payment_intent_id, currency, subtotal_cents, total_amount_cents, amount_due_cents,
                      billing_period_start, billing_period_end, updated_at) VALUES
 ('inv_1', 'ten_f', 'cus_f', '1-PROCESSING', 'manual', 'finalized', 'processing', true, 'pi_1', 'USD', 1000, 1000, 1000, '2026-11-01Z', '2026-12-01Z', '2026-12-02Z'),
 ('inv_2', 'ten_f', 'cus_f', '2-FAILED', 'manual', 'finalized', 'failed', true, 'pi_2', 'USD', 1000, 1000, 1000, '2026-11-01Z', '2026-12-01Z', '2026-12-02Z'),
 ('inv_3', 'ten_f', 'cus_f', '3-FAILED-OLD', NULL, 'finalized', 'failed', true, 'pi_3', 'USD', 1000, 1000, 1000, '2026-11-01Z', '2026-12-01Z', '2026-12-02Z'),
 ('inv_4', 'ten_f', 'cus_f', '4-USAGE', 'subscription_cycle', 'finalized', 'failed', true, 'pi_4', 'USD', 1000, 1000, 1000, '2026-11-01Z', '2026-12-01Z', '2026-12-02Z'),
 ('inv_5', 'ten_f', 'cus_f', '5-PENDING', 'manual', 'finalized', 'pending', true, NULL, 'USD', 1000, 1000, 1000, '2026-11-01Z', '2026-12-01Z', '2026-12-02Z');`)

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	got := onePlanScalar[string](t, db, `SELECT string_agg(concat_ws(' ', invoice_number, payment_status,
		CASE WHEN auto_charge_pending THEN 'queued' ELSE 'out' END, updated_at = '2026-12-02Z'), '; ' ORDER BY id) FROM invoices`)
	if want := "1-PROCESSING unknown queued t; 2-FAILED failed out t; 3-FAILED-OLD failed out t; 4-USAGE failed queued t; 5-PENDING pending queued t"; got != want {
		t.Errorf("after Up:\n%s\nwant:\n%s", got, want)
	}
	check := func() string {
		return onePlanScalar[string](t, db, `SELECT (pg_get_constraintdef(oid) LIKE '%processing%') || ' ' || convalidated
			FROM pg_constraint WHERE conname = 'invoices_payment_status_check'`)
	}
	if got := check(); got != "false true" {
		t.Errorf("the CHECK allows processing, is validated: %s; want false true", got)
	}
	if _, err := down(ctx, dsn, files, oneInFlightVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := check(); got != "true false" {
		t.Errorf("after Down the CHECK allows processing, is validated: %s; want true false", got)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
