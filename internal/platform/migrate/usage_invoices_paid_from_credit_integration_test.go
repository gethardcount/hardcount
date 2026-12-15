package migrate

import (
	"context"
	"database/sql"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/gate"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// usageCreditVersion is 00279_usage_invoices_paid_from_credit.sql.
const usageCreditVersion = 279

// usageCreditSeed is a database at the release before 00279, in USD, amounts
// in cents:
//   - acme: an active subscription, 10000 of credit, A-1, a period invoice
//     of 4000 a bank declined, which the charge took out of the queue, and
//     A-2, the 1000 invoice of an earlier subscription's cancel, taken out of
//     the queue;
//   - bolt: an active subscription, 1000 of credit, and B-1, a period
//     invoice of 4000 a bank declined, which the decline left queued, still
//     holding the declined PaymentIntent;
//   - cara: no subscription and no credit, and one invoice of each other
//     kind: C-OUT, a cancel's invoice taken out of the queue; C-HELD, a
//     threshold invoice declined, with a stale charge hold; C-PROC, a period
//     invoice whose card payment is processing; C-QUEUED, a period invoice
//     already queued; C-MANUAL and C-OLD, an operator's invoices, stamped
//     manual and from before the stamp, declined; C-OFF, a period invoice
//     written off.
//
// It is raw SQL: this release charges no card for a period invoice, so it
// cannot make the declined ones.
const usageCreditSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_u', 'Usage', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_a', 'ten_u', 'acme', 'Acme'), ('cus_b', 'ten_u', 'bolt', 'Bolt'), ('cus_c', 'ten_u', 'cara', 'Cara');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_u', 'ten_u', 'usage', 'Usage', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_a', 'ten_u', 'acme', 'A', 'cus_a', 'active', 'pln_u', '2026-10-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_b', 'ten_u', 'bolt', 'B', 'cus_b', 'active', 'pln_u', '2026-10-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source) VALUES
 ('ten_u', 'sub_a', 'pln_u', '2026-10-01Z', 'test'), ('ten_u', 'sub_b', 'pln_u', '2026-10-01Z', 'test');
INSERT INTO customer_credit_ledger (tenant_id, customer_id, entry_type, amount_cents, balance_after, description, currency, created_at) VALUES
 ('ten_u', 'cus_a', 'grant', 10000, 10000, 'prepaid', 'USD', '2026-10-01Z'),
 ('ten_u', 'cus_b', 'grant', 1000, 1000, 'prepaid', 'USD', '2026-10-01Z');
INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, billing_reason, status, payment_status,
                      auto_charge_pending, auto_charge_claimed_until, last_payment_error, currency,
                      subtotal_cents, total_amount_cents, amount_due_cents,
                      billing_period_start, billing_period_end, issued_at) VALUES
 ('inv_a', 'ten_u', 'cus_a', 'sub_a', 'A-1', 'subscription_cycle', 'finalized', 'failed', false, NULL, 'Your card was declined.', 'USD', 4000, 4000, 4000, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_a2', 'ten_u', 'cus_a', NULL, 'A-2', 'subscription_cancel', 'finalized', 'pending', false, NULL, NULL, 'USD', 1000, 1000, 1000, '2026-10-01Z', '2026-10-15Z', '2026-10-15Z'),
 ('inv_b', 'ten_u', 'cus_b', 'sub_b', 'B-1', 'subscription_cycle', 'finalized', 'failed', true, NULL, 'Your card was declined.', 'USD', 4000, 4000, 4000, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_c_out', 'ten_u', 'cus_c', NULL, 'C-OUT', 'subscription_cancel', 'finalized', 'pending', false, NULL, NULL, 'USD', 1500, 1500, 1500, '2026-11-01Z', '2026-11-20Z', '2026-11-20Z'),
 ('inv_c_held', 'ten_u', 'cus_c', NULL, 'C-HELD', 'threshold', 'finalized', 'failed', false, '2026-12-01Z', NULL, 'USD', 700, 700, 700, '2026-11-01Z', '2026-11-10Z', '2026-11-10Z'),
 ('inv_c_proc', 'ten_u', 'cus_c', NULL, 'C-PROC', 'subscription_cycle', 'finalized', 'processing', true, NULL, NULL, 'USD', 900, 900, 900, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_c_queued', 'ten_u', 'cus_c', NULL, 'C-QUEUED', 'subscription_cycle', 'finalized', 'pending', true, NULL, NULL, 'USD', 600, 600, 600, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_c_manual', 'ten_u', 'cus_c', NULL, 'C-MANUAL', 'manual', 'finalized', 'failed', false, NULL, 'Your card was declined.', 'USD', 2500, 2500, 2500, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_c_old', 'ten_u', 'cus_c', NULL, 'C-OLD', NULL, 'finalized', 'failed', false, NULL, 'Your card was declined.', 'USD', 2500, 2500, 2500, '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('inv_c_off', 'ten_u', 'cus_c', NULL, 'C-OFF', 'subscription_cycle', 'uncollectible', 'failed', false, NULL, NULL, 'USD', 800, 800, 800, '2026-10-01Z', '2026-11-01Z', '2026-11-01Z');
UPDATE invoices SET stripe_payment_intent_id = 'pi_b1', failure_notified_pi = 'pi_b1' WHERE id = 'inv_b';`

// The upgrade stops while a usage invoice's card payment waits for Stripe's
// answer, names it, and changes nothing; the note's count finds the same
// one. Once it is answered, the upgrade puts each open usage invoice back in
// the queue as pending, the ones the note's query lists, and leaves the
// rest; it stamps no invoice as emailed. A decline redelivered for a
// re-queued invoice leaves it queued. Then the gate counts each re-queued
// invoice, a cancel's too, against its customer's credit, a billing run pays
// it from that credit, and a later purchase of credit lifts the gate's
// refusal and pays what was left.
func TestUsageInvoicesPaidFromCredit_RequeuesOpenUsageInvoices(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_usage_paid_from_credit")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, usageCreditVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	// It stops before 00280, so a refusal added later cannot fail this test.
	upTo279 := filesBefore(t, usageCreditVersion+1)
	execBypass(t, db, usageCreditSeed)
	before := usageInvoiceStates(t, db)

	listed := map[string]int64{}
	usageCreditRows(t, db, `SELECT invoice_number, credit_cents FROM (`+noteBlock(t, "00279", "**Before you upgrade, run this query,**")+`) q`,
		func(rows *sql.Rows) error {
			var number string
			var credit int64
			err := rows.Scan(&number, &credit)
			listed[number] = credit
			return err
		})
	if want := map[string]int64{"A-1": 10000, "A-2": 10000, "B-1": 1000, "C-OUT": 0, "C-HELD": 0}; !maps.Equal(listed, want) {
		t.Fatalf("the note's query lists %v, want %v", listed, want)
	}
	count := noteBlock(t, "00279", "**Check too that no card payment")
	if n := usageCreditCount(t, db, count); n != 1 {
		t.Fatalf("the note's count is %d, want 1", n)
	}

	err := up(ctx, dsn, upTo279)
	if err == nil {
		t.Fatal("the upgrade ran with a card payment waiting for its answer")
	}
	for _, w := range []string{
		"\n  account ten_u, live mode: invoice C-PROC (inv_c_proc), 900 cents USD due, payment processing",
		"docs/upgrades.md#migration-00279-usage-invoices-are-paid-from-credit-only",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 1 {
		t.Errorf("the error names %d invoices, want 1: %v", n, err)
	}
	if got := usageInvoiceStates(t, db); !maps.Equal(got, before) {
		t.Errorf("the stopped upgrade changed invoices: %v, was %v", got, before)
	}

	// v0.12.0 hears the bank's decline.
	execBypass(t, db, `UPDATE invoices SET payment_status = 'failed', auto_charge_pending = false WHERE id = 'inv_c_proc'`)
	if n := usageCreditCount(t, db, count); n != 0 {
		t.Fatalf("the note's count is %d after the answer, want 0", n)
	}
	if err := up(ctx, dsn, upTo279); err != nil {
		t.Fatalf("Up with every payment answered: %v", err)
	}
	queued := "pending queued "
	if got, want := usageInvoiceStates(t, db), map[string]string{
		"A-1": queued, "A-2": queued, "B-1": queued, "C-OUT": queued, "C-HELD": queued, "C-PROC": queued, "C-QUEUED": queued,
		"C-MANUAL": "failed out Your card was declined.", "C-OLD": "failed out Your card was declined.", "C-OFF": "failed out ",
	}; !maps.Equal(got, want) {
		t.Errorf("after the upgrade:\n%v\nwant:\n%v", got, want)
	}
	if n := usageCreditCount(t, db, `SELECT count(*) FROM invoices WHERE invoice_emailed_at IS NOT NULL`); n != 0 {
		t.Errorf("%d invoices stamped as emailed, want 0: each is emailed once if credit does not pay it", n)
	}

	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	addColumnsTheCodeReads(t, db)
	srv := api.NewServer(postgres.NewDB(db, 30*time.Second), clock.NewFake(at), nil)
	ctx = postgres.WithLivemode(clock.WithEffectiveNow(ctx, at), true)
	// Stripe redelivers B-1's decline: it is recorded, and B-1 stays queued.
	if _, _, err := invoice.NewPostgresStore(postgres.NewDB(db, 30*time.Second)).MarkPaymentFailedReportingTransition(ctx, "ten_u", "inv_b",
		domain.PaymentFailureReport{PaymentIntentID: "pi_b1", Message: "Your card was declined."}, nil); err != nil {
		t.Fatalf("redeliver B-1's decline: %v", err)
	}
	if got := usageInvoiceStates(t, db)["B-1"]; got != queued {
		t.Errorf("B-1 after its decline was redelivered: %q, want %q", got, queued)
	}

	execBypass(t, db, `UPDATE customers SET stop_when_credit_runs_out = TRUE WHERE id IN ('cus_a', 'cus_b')`)
	gates := gate.NewService(gate.NewPostgresStore(postgres.NewDB(db, 30*time.Second)), srv.BillingEngine)
	ask := func(customer string, serve bool, left int64) {
		t.Helper()
		d, err := gates.Ask(ctx, "ten_u", customer)
		if err != nil {
			t.Fatalf("ask the gate for %s: %v", customer, err)
		}
		got := int64(-1) // no estimate
		if d.EstimatedRemainingCents != nil {
			got = *d.EstimatedRemainingCents
		}
		if d.Serve != serve || got != left {
			t.Errorf("the gate for %s: serve %v, %d left (%s); want serve %v, %d left", customer, d.Serve, got, d.Reason, serve, left)
		}
	}
	collect := func() {
		t.Helper()
		if _, errs := srv.BillingEngine.CollectQueuedInvoices(ctx, 50, nil); len(errs) > 0 {
			t.Logf("billing run: %v", errs) // C-HELD's hold refuses its claim
		}
	}

	// Before any billing run, the gate counts each re-queued invoice.
	ask("acme", true, 5000)
	ask("bolt", false, 0)

	// The first run pays A-1 and A-2 from Acme's credit, and draws all of Bolt's.
	collect()
	if got := usageInvoiceStates(t, db); got["A-1"] != "paid " || got["A-2"] != "paid " || got["B-1"] != queued {
		t.Errorf("after the first run: A-1 %q, A-2 %q, B-1 %q", got["A-1"], got["A-2"], got["B-1"])
	}
	if a, b := usageCreditBalance(t, db, "cus_a"), usageCreditBalance(t, db, "cus_b"); a != 5000 || b != 0 {
		t.Errorf("credit after the first run: acme %d, bolt %d; want 5000, 0", a, b)
	}

	// Bolt buys 5000 of credit: the gate serves at once, counting B-1's 3000.
	grant := int64(5000)
	topup, err := srv.InvoiceSvc.Create(ctx, "ten_u", invoice.CreateInput{
		CustomerID: "cus_b", Currency: "USD",
		LineItems: []invoice.AddLineItemInput{{Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 5000, CommitGrantedCents: &grant}},
	})
	if err != nil {
		t.Fatalf("create Bolt's top-up: %v", err)
	}
	if _, err := srv.InvoiceSvc.RecordOfflinePayment(ctx, "ten_u", topup.ID, ""); err != nil {
		t.Fatalf("pay Bolt's top-up: %v", err)
	}
	ask("bolt", true, 2000)

	// The next run pays B-1 from it.
	collect()
	if got := usageInvoiceStates(t, db)["B-1"]; got != "paid " {
		t.Errorf("after Bolt's purchase and a run, B-1 is %q, want paid", got)
	}
	if b := usageCreditBalance(t, db, "cus_b"); b != 2000 {
		t.Errorf("Bolt's credit is %d, want 2000", b)
	}
}

// usageInvoiceStates is each seeded invoice's state by number: its status
// when not finalized, else its payment status and whether it is queued,
// then last_payment_error.
func usageInvoiceStates(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	got := map[string]string{}
	usageCreditRows(t, db, `SELECT invoice_number,
		CASE WHEN status = 'finalized'
		     THEN payment_status || CASE WHEN auto_charge_pending THEN ' queued ' ELSE ' out ' END
		     ELSE CASE WHEN status = 'uncollectible' THEN payment_status || ' out ' ELSE status::text || ' ' END END
		  || COALESCE(last_payment_error, '')
		FROM invoices WHERE tenant_id = 'ten_u' AND invoice_number IS NOT NULL AND billing_reason IS DISTINCT FROM 'topup'`,
		func(rows *sql.Rows) error {
			var number, state string
			err := rows.Scan(&number, &state)
			got[number] = state
			return err
		})
	return got
}

func usageCreditBalance(t *testing.T, db *sql.DB, customerID string) int64 {
	t.Helper()
	return usageCreditCount(t, db, `SELECT COALESCE(sum(amount_cents), 0) FROM customer_credit_ledger WHERE customer_id = '`+customerID+`'`)
}

func usageCreditCount(t *testing.T, db *sql.DB, q string) int64 {
	t.Helper()
	var n int64
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		return tx.QueryRow(q).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func usageCreditRows(t *testing.T, db *sql.DB, q string, scan func(*sql.Rows) error) {
	t.Helper()
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		rows, err := tx.Query(q)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
}
