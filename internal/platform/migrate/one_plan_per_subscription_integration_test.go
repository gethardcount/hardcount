package migrate

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/api"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// onePlanVersion is 00260_one_plan_per_subscription.sql; 00261 validates its
// constraints and 00262 builds the plan index.
const onePlanVersion = 260

// onePlanSeed is every shape of data v0.11.0's schema can hold for
// subscription items, written with raw SQL because no release since writes
// items. All live mode unless named, for tenant ten_op, each open period
// Nov 1 to Dec 1:
//   - sub_one: one live item and one interval row, with a plan change
//     scheduled at the period's end, as every v0.11.0 flow leaves it.
//   - sub_multi: three live items. si_m1 and si_m2 were created with the
//     subscription (si_m1 first by id), si_m2 with a scheduled change; si_m3
//     was added on Nov 10 at noon. si_mr was removed on Nov 5, its row
//     overlapping si_m1's. A canceled sub_taken holds the code "multi-2".
//   - sub_seq: one item an earlier release moved from pln_d to pln_c on
//     Nov 15: two rows, one after the other. si_sx's row (Oct 20 to Nov 20)
//     overlaps both and ends after the first: the kept item's rows stay.
//   - sub_hist: its live item si_h was added on Nov 1 after si_h1 and si_h2
//     were removed then; those two overlapped each other, not si_h, and end
//     together, so the higher row id stays.
//   - sub_late: si_l1's row lies in closed periods (Aug 1 to Oct 15); si_l2,
//     created after it, has a row overlapping it that reaches into the open
//     period (Sep 1 to Nov 10); the live si_l was added on Nov 10. The row
//     that reaches further forward stays, so its days stay billed.
//   - sub_gone: canceled, both items removed (si_g2 last), their rows
//     overlapping.
//   - sub_cxl: canceled, two live items, each with a scheduled change: no
//     canceled subscription keeps one.
//   - sub_none: canceled before it started, with no item row.
//   - sub_test (test mode): two live items, created together.
//
// Each plan prices its own meter at 1c a call. The calls are the customers'
// of cus_2 and cus_3 in November, which the engine check at the end bills.
const onePlanSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_op', 'One plan', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_1', 'ten_op', 'c1', 'C1'), ('cus_2', 'ten_op', 'c2', 'C2'), ('cus_3', 'ten_op', 'c3', 'C3');
INSERT INTO meters (id, tenant_id, event_name, name, unit)
 SELECT 'mtr_' || c, 'ten_op', c || '_calls', upper(c) || ' calls', 'calls' FROM unnest(ARRAY['a', 'b', 'c', 'd']) c;
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval)
 SELECT 'pln_' || c, 'ten_op', c, upper(c), 'USD', 'monthly' FROM unnest(ARRAY['a', 'b', 'c', 'd']) c;
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id)
 SELECT 'prc_' || c, 'ten_op', 'pln_' || c, 'mtr_' || c FROM unnest(ARRAY['a', 'b', 'c', 'd']) c;
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, mode, unit_amount_cents)
 SELECT 'ten_op', id, '-infinity', 'per_unit', 1 FROM plan_prices;

INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, started_at, current_billing_period_start, current_billing_period_end, next_billing_at, created_at, cancel_at_period_end) VALUES
 ('sub_one', 'ten_op', 'one', 'One', 'cus_1', 'active', '2026-10-05 10:00Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-10-05 10:00Z', false),
 ('sub_multi', 'ten_op', 'multi', 'Multi', 'cus_2', 'active', '2026-09-01 08:00Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-09-01 08:00Z', true),
 ('sub_taken', 'ten_op', 'multi-2', 'Taken', 'cus_2', 'canceled', '2026-08-01Z', '2026-08-01Z', '2026-09-01Z', '2026-09-01Z', '2026-08-01Z', false),
 ('sub_seq', 'ten_op', 'seq', 'Seq', 'cus_1', 'active', '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-08-01Z', false),
 ('sub_hist', 'ten_op', 'hist', 'Hist', 'cus_3', 'active', '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-08-01Z', false),
 ('sub_late', 'ten_op', 'late', 'Late', 'cus_3', 'active', '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-08-01Z', false),
 ('sub_gone', 'ten_op', 'gone', 'Gone', 'cus_1', 'canceled', '2026-06-01Z', '2026-07-01Z', '2026-08-01Z', '2026-08-01Z', '2026-06-01Z', false),
 ('sub_cxl', 'ten_op', 'cxl', 'Cxl', 'cus_1', 'canceled', '2026-08-01Z', '2026-08-01Z', '2026-09-01Z', '2026-09-01Z', '2026-08-01Z', false);
UPDATE subscriptions SET canceled_at = '2026-07-10Z' WHERE id = 'sub_gone';
UPDATE subscriptions SET canceled_at = '2026-08-20Z' WHERE id = 'sub_cxl';
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, canceled_at, created_at) VALUES
 ('sub_none', 'ten_op', 'none', 'None', 'cus_1', 'canceled', '2026-06-01Z', '2026-06-01Z');

INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, pending_plan_id, pending_plan_effective_at, created_at, deleted_at) VALUES
 ('si_one', 'ten_op', 'sub_one', 'pln_a', 'pln_b', '2026-12-01Z', '2026-10-05 10:00Z', NULL),
 ('si_m1', 'ten_op', 'sub_multi', 'pln_a', NULL, NULL, '2026-09-01 08:00Z', NULL),
 ('si_m2', 'ten_op', 'sub_multi', 'pln_b', 'pln_d', '2026-12-01Z', '2026-09-01 08:00Z', NULL),
 ('si_m3', 'ten_op', 'sub_multi', 'pln_c', NULL, NULL, '2026-11-10 12:00Z', NULL),
 ('si_mr', 'ten_op', 'sub_multi', 'pln_d', NULL, NULL, '2026-09-01 08:00Z', '2026-11-05Z'),
 ('si_taken', 'ten_op', 'sub_taken', 'pln_b', NULL, NULL, '2026-08-01Z', NULL),
 ('si_seq', 'ten_op', 'sub_seq', 'pln_c', NULL, NULL, '2026-08-01Z', NULL),
 ('si_sx', 'ten_op', 'sub_seq', 'pln_a', NULL, NULL, '2026-10-20Z', '2026-11-20Z'),
 ('si_h1', 'ten_op', 'sub_hist', 'pln_a', NULL, NULL, '2026-08-01Z', '2026-11-01Z'),
 ('si_h2', 'ten_op', 'sub_hist', 'pln_b', NULL, NULL, '2026-08-01Z', '2026-11-01Z'),
 ('si_h', 'ten_op', 'sub_hist', 'pln_c', NULL, NULL, '2026-11-01 09:00Z', NULL),
 ('si_l1', 'ten_op', 'sub_late', 'pln_a', NULL, NULL, '2026-08-01Z', '2026-10-15Z'),
 ('si_l2', 'ten_op', 'sub_late', 'pln_b', NULL, NULL, '2026-09-01Z', '2026-11-10Z'),
 ('si_l', 'ten_op', 'sub_late', 'pln_c', NULL, NULL, '2026-11-10Z', NULL),
 ('si_g1', 'ten_op', 'sub_gone', 'pln_a', NULL, NULL, '2026-06-01Z', '2026-07-05Z'),
 ('si_g2', 'ten_op', 'sub_gone', 'pln_b', NULL, NULL, '2026-06-01Z', '2026-07-08Z'),
 ('si_c1', 'ten_op', 'sub_cxl', 'pln_a', 'pln_b', '2026-09-01Z', '2026-08-01Z', NULL),
 ('si_c2', 'ten_op', 'sub_cxl', 'pln_c', 'pln_d', '2026-09-01Z', '2026-08-01Z', NULL);
UPDATE subscription_items SET plan_changed_at = '2026-11-15Z' WHERE id = 'si_seq';

INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_op', 'sub_one', 'si_one', 'pln_a', '2026-10-05Z', NULL, 'create'),
 ('ten_op', 'sub_multi', 'si_m1', 'pln_a', '2026-09-01Z', NULL, 'create'),
 ('ten_op', 'sub_multi', 'si_m2', 'pln_b', '2026-09-01Z', NULL, 'create'),
 ('ten_op', 'sub_multi', 'si_m3', 'pln_c', '2026-11-10 12:00Z', NULL, 'add'),
 ('ten_op', 'sub_multi', 'si_mr', 'pln_d', '2026-09-01Z', '2026-11-05Z', 'create'),
 ('ten_op', 'sub_taken', 'si_taken', 'pln_b', '2026-08-01Z', '2026-08-20Z', 'create'),
 ('ten_op', 'sub_seq', 'si_seq', 'pln_d', '2026-08-01Z', '2026-11-15Z', 'create'),
 ('ten_op', 'sub_seq', 'si_seq', 'pln_c', '2026-11-15Z', NULL, 'plan'),
 ('ten_op', 'sub_seq', 'si_sx', 'pln_a', '2026-10-20Z', '2026-11-20Z', 'add'),
 ('ten_op', 'sub_hist', 'si_h', 'pln_c', '2026-11-01 09:00Z', NULL, 'add'),
 ('ten_op', 'sub_late', 'si_l1', 'pln_a', '2026-08-01Z', '2026-10-15Z', 'create'),
 ('ten_op', 'sub_late', 'si_l2', 'pln_b', '2026-09-01Z', '2026-11-10Z', 'add'),
 ('ten_op', 'sub_late', 'si_l', 'pln_c', '2026-11-10Z', NULL, 'add'),
 ('ten_op', 'sub_gone', 'si_g1', 'pln_a', '2026-06-01Z', '2026-07-05Z', 'create'),
 ('ten_op', 'sub_gone', 'si_g2', 'pln_b', '2026-06-01Z', '2026-07-08Z', 'create'),
 ('ten_op', 'sub_cxl', 'si_c1', 'pln_a', '2026-08-01Z', '2026-08-20Z', 'create'),
 ('ten_op', 'sub_cxl', 'si_c2', 'pln_c', '2026-08-01Z', '2026-08-20Z', 'create');
INSERT INTO billing_intervals (id, tenant_id, subscription_id, subscription_item_id, plan_id, starts_at, ends_at, source) VALUES
 ('hc_biv_h1', 'ten_op', 'sub_hist', 'si_h1', 'pln_a', '2026-08-01Z', '2026-11-01Z', 'create'),
 ('hc_biv_h2', 'ten_op', 'sub_hist', 'si_h2', 'pln_b', '2026-08-01Z', '2026-11-01Z', 'create');

INSERT INTO usage_events (tenant_id, customer_id, meter_id, quantity, "timestamp") VALUES
 ('ten_op', 'cus_2', 'mtr_c', 300, '2026-11-05Z'), ('ten_op', 'cus_2', 'mtr_c', 20, '2026-11-20Z'),
 ('ten_op', 'cus_3', 'mtr_b', 6, '2026-11-05Z'), ('ten_op', 'cus_3', 'mtr_b', 50, '2026-11-15Z'),
 ('ten_op', 'cus_3', 'mtr_c', 400, '2026-11-05Z'), ('ten_op', 'cus_3', 'mtr_c', 21, '2026-11-15Z');

SELECT set_config('app.livemode', 'off', true);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_t', 'ten_op', 'ct', 'CT');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, started_at, current_billing_period_start, current_billing_period_end, next_billing_at, created_at) VALUES
 ('sub_test', 'ten_op', 'multi', 'Test', 'cus_t', 'active', '2026-11-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z', '2026-11-01Z');
INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, created_at) VALUES
 ('si_t1', 'ten_op', 'sub_test', 'pln_a', '2026-11-01Z'), ('si_t2', 'ten_op', 'sub_test', 'pln_b', '2026-11-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, starts_at, source) VALUES
 ('ten_op', 'sub_test', 'si_t1', 'pln_a', '2026-11-01Z', 'create'),
 ('ten_op', 'sub_test', 'si_t2', 'pln_b', '2026-11-01Z', 'create');
`

// The subscriptions and billing intervals after the Up, one line per row.
// The split subscriptions' ids are new, so a row names a subscription by its
// code and mode.
const (
	onePlanSubs = `SELECT string_agg(concat_ws(' | ', s.code, s.livemode, s.display_name, s.status, s.customer_id,
		coalesce(s.plan_id, '-'), coalesce(s.pending_plan_id, '-'), coalesce(to_char(s.pending_plan_effective_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), '-'),
		coalesce(to_char(s.started_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), '-'), to_char(s.created_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'),
		coalesce(to_char(s.current_billing_period_start AT TIME ZONE 'UTC', 'MM-DD'), '-'), coalesce(to_char(s.next_billing_at AT TIME ZONE 'UTC', 'MM-DD'), '-'),
		s.cancel_at_period_end), E'\n' ORDER BY s.livemode DESC, s.code) FROM subscriptions s`
	onePlanRows = `SELECT string_agg(concat_ws(' | ', s.code, s.livemode, b.plan_id,
		to_char(b.starts_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), coalesce(to_char(b.ends_at AT TIME ZONE 'UTC', 'MM-DD HH24:MI'), 'open')),
		E'\n' ORDER BY s.livemode DESC, s.code, b.starts_at) FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id`
	onePlanWritten = `SELECT (SELECT count(*) FROM audit_log) + (SELECT count(*) FROM webhook_outbox) + (SELECT count(*) FROM invoices)`
)

// wantOnePlanSubs is every subscription after the Up. si_m2's code
// "multi-2" is taken, so its subscription is "multi-si_m2"; si_m3's started
// when the item was added, after sub_multi's start; both keep sub_multi's
// period, next billing instant and scheduled cancel. Each split is named
// after its plan (A to D), and the original keeps its name. sub_gone takes
// the plan of si_g2, removed last; sub_none, with no item, takes none.
// sub_cxl and cxl-2 are canceled, so neither keeps its item's scheduled
// change. The test-mode split takes "multi-2", free in test mode.
const wantOnePlanSubs = `cxl | t | Cxl | canceled | cus_1 | pln_a | - | - | 08-01 00:00 | 08-01 00:00 | 08-01 | 09-01 | f
cxl-2 | t | C | canceled | cus_1 | pln_c | - | - | 08-01 00:00 | 08-01 00:00 | 08-01 | 09-01 | f
gone | t | Gone | canceled | cus_1 | pln_b | - | - | 06-01 00:00 | 06-01 00:00 | 07-01 | 08-01 | f
hist | t | Hist | active | cus_3 | pln_c | - | - | 08-01 00:00 | 08-01 00:00 | 11-01 | 12-01 | f
late | t | Late | active | cus_3 | pln_c | - | - | 08-01 00:00 | 08-01 00:00 | 11-01 | 12-01 | f
multi | t | Multi | active | cus_2 | pln_a | - | - | 09-01 08:00 | 09-01 08:00 | 11-01 | 12-01 | t
multi-2 | t | Taken | canceled | cus_2 | pln_b | - | - | 08-01 00:00 | 08-01 00:00 | 08-01 | 09-01 | f
multi-3 | t | C | active | cus_2 | pln_c | - | - | 11-10 12:00 | 11-10 12:00 | 11-01 | 12-01 | t
multi-si_m2 | t | B | active | cus_2 | pln_b | pln_d | 12-01 00:00 | 09-01 08:00 | 09-01 08:00 | 11-01 | 12-01 | t
none | t | None | canceled | cus_1 | - | - | - | - | 06-01 00:00 | - | - | f
one | t | One | active | cus_1 | pln_a | pln_b | 12-01 00:00 | 10-05 10:00 | 10-05 10:00 | 11-01 | 12-01 | f
seq | t | Seq | active | cus_1 | pln_c | - | - | 08-01 00:00 | 08-01 00:00 | 11-01 | 12-01 | f
multi | f | Test | active | cus_t | pln_a | - | - | 11-01 00:00 | 11-01 00:00 | 11-01 | 12-01 | f
multi-2 | f | B | active | cus_t | pln_b | - | - | 11-01 00:00 | 11-01 00:00 | 11-01 | 12-01 | f`

// wantOnePlanRows is every billing interval after the Up. Deleted:
//   - si_mr's row: it overlaps si_m1's, the kept item's;
//   - si_sx's row: it overlaps both of si_seq's, which stay though the first
//     ends before it;
//   - si_h1's row: it overlaps si_h2's, which ends with it and has the
//     higher id (si_h2's stays, as it ends when si_h's starts);
//   - si_l1's row: it overlaps si_l2's, which ends later and stays though
//     si_l2 was created after si_l1;
//   - si_g1's row: it overlaps si_g2's, the kept item's.
const wantOnePlanRows = `cxl | t | pln_a | 08-01 00:00 | 08-20 00:00
cxl-2 | t | pln_c | 08-01 00:00 | 08-20 00:00
gone | t | pln_b | 06-01 00:00 | 07-08 00:00
hist | t | pln_b | 08-01 00:00 | 11-01 00:00
hist | t | pln_c | 11-01 09:00 | open
late | t | pln_b | 09-01 00:00 | 11-10 00:00
late | t | pln_c | 11-10 00:00 | open
multi | t | pln_a | 09-01 00:00 | open
multi-2 | t | pln_b | 08-01 00:00 | 08-20 00:00
multi-3 | t | pln_c | 11-10 12:00 | open
multi-si_m2 | t | pln_b | 09-01 00:00 | open
one | t | pln_a | 10-05 00:00 | open
seq | t | pln_d | 08-01 00:00 | 11-15 00:00
seq | t | pln_c | 11-15 00:00 | open
multi | f | pln_a | 11-01 00:00 | open
multi-2 | f | pln_b | 11-01 00:00 | open`

// TestOnePlanPerSubscription_UpAndDown proves what 00260 to 00262 do to each
// shape of item data v0.11.0's schema holds (onePlanSeed):
//   - a subscription takes the plan of its oldest live item; each other live
//     item becomes a subscription of its own, named after its plan, with the
//     item's plan and interval rows, the original's customer, period, next
//     billing instant and scheduled cancel, a start no earlier than the
//     item's creation, and a unique code;
//   - only an active subscription keeps its item's scheduled change;
//   - a removed item's row is deleted when it overlaps a row of the kept
//     item or a removed row that ends later, and rows one after the other
//     stay;
//   - a canceled subscription with no live item takes the plan of the item
//     removed last, one with no item row none;
//   - nothing is written to the audit log, the outbox or the invoices;
//   - the items table, its trigger function and billing_intervals'
//     item column are gone, the constraints are validated, and the database
//     refuses an active subscription with no plan and two overlapping rows
//     of one subscription.
//
// The engine then closes two periods, each billing a plan's calls only
// while a row puts the subscription on it:
//   - multi-3's, the subscription made from si_m3, which v0.11.0 billed on
//     sub_multi's invoice: C's 20 calls of Nov 20, not its 300 of Nov 5,
//     before the item was added;
//   - sub_late's, which keeps si_l2's row: B's 6 calls of Nov 5, then C's
//     21 of Nov 15. B's calls of Nov 15 and C's of Nov 5 are not its.
//
// The Down brings the items back, one per subscription with a plan, and the
// Up runs again on what it leaves.
//
// Mutation: an Up that drops the other live items instead of splitting them
// loses multi-3 and multi-si_m2; one that keeps the overlapping removed
// rows fails its own exclusion constraint; one that ranks removed rows by
// their item's creation keeps si_l1's row and deletes si_l2's, and sub_late's
// close loses B's 6 calls.
func TestOnePlanPerSubscription_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_one_plan")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, onePlanVersion)); err != nil {
		t.Fatalf("Up to the baseline: %v", err)
	}
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.Exec(onePlanSeed)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	writtenBefore := onePlanScalar[int](t, db, onePlanWritten)
	// The Up stops before 00270, which refuses the scheduled changes this seed
	// holds; 00260 is what is tested here.

	if err := up(ctx, dsn, filesBefore(t, scheduledPlanChangesVersion)); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got := onePlanScalar[string](t, db, onePlanSubs); got != wantOnePlanSubs {
		t.Errorf("subscriptions after the Up:\n%s\nwant:\n%s", got, wantOnePlanSubs)
	}
	if got := onePlanScalar[string](t, db, onePlanRows); got != wantOnePlanRows {
		t.Errorf("billing intervals after the Up:\n%s\nwant:\n%s", got, wantOnePlanRows)
	}
	if got := onePlanScalar[int](t, db, onePlanWritten); got != writtenBefore {
		t.Errorf("the Up wrote %d audit, outbox or invoice rows, want none", got-writtenBefore)
	}
	if tableExists(t, db, "public.subscription_items") {
		t.Error("after the Up, subscription_items still exists")
	}
	if columnExists(t, db, "billing_intervals", "subscription_item_id") {
		t.Error("after the Up, billing_intervals.subscription_item_id still exists")
	}
	if n := onePlanScalar[int](t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'keep_subscription_item_rows'`); n != 0 {
		t.Error("after the Up, keep_subscription_item_rows still exists")
	}
	const unvalidated = `SELECT coalesce(string_agg(conname, ' ' ORDER BY conname), '') FROM pg_constraint
		WHERE conrelid = 'subscriptions'::regclass AND NOT convalidated`
	if got := onePlanScalar[string](t, db, unvalidated); got != "" {
		t.Errorf("after the Up, constraints not validated: %s", got)
	}
	if got := onePlanRefusedBy(t, db, `UPDATE subscriptions SET plan_id = NULL WHERE id = 'sub_one'`); got != "subscriptions_plan_check" {
		t.Errorf("an active subscription with no plan: refused by %q, want subscriptions_plan_check", got)
	}
	if got := onePlanRefusedBy(t, db, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source)
		VALUES ('ten_op', 'sub_one', 'pln_b', '2026-11-20Z', '2026-11-21Z', 'test')`); got != "billing_intervals_no_overlap" {
		t.Errorf("a row overlapping sub_one's open row: refused by %q, want billing_intervals_no_overlap", got)
	}

	// The engine closes multi-3's period as it would have closed si_m3's.
	closeAt := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	clk := clock.NewFake(closeAt)
	addColumnsTheCodeReads(t, db)
	srv := api.NewServer(postgres.NewDB(db, 30*time.Second), clk, nil)
	split := onePlanScalar[string](t, db, `SELECT id FROM subscriptions WHERE code = 'multi-3' AND livemode`)
	at := postgres.WithLivemode(clock.WithEffectiveNow(ctx, closeAt), true)
	if n, err := srv.BillingEngine.BillDueNow(at, "ten_op", split); err != nil || n != 1 {
		t.Fatalf("close multi-3's period: %d invoices, %v; want 1", n, err)
	}
	// The subscription's id is the migration's own, so it goes into the query
	// as is.
	const billed = `SELECT string_agg(concat_ws(' | ', l.line_type, l.description, l.quantity, l.amount_cents), E'\n' ORDER BY l.description)
		FROM invoice_line_items l JOIN invoices i ON i.id = l.invoice_id WHERE i.subscription_id = `
	if got, want := onePlanScalar[string](t, db, billed+"'"+split+"'"), "usage | C calls (calls) | 20 | 20"; got != want {
		t.Errorf("multi-3's close billed:\n%s\nwant:\n%s", got, want)
	}

	// The engine closes sub_late's period with si_l2's row in it.
	if n, err := srv.BillingEngine.BillDueNow(at, "ten_op", "sub_late"); err != nil || n != 1 {
		t.Fatalf("close sub_late's period: %d invoices, %v; want 1", n, err)
	}
	wantLate := "usage | B calls (calls) | 6 | 6\nusage | C calls (calls) | 21 | 21"
	if got := onePlanScalar[string](t, db, billed+"'sub_late'"); got != wantLate {
		t.Errorf("sub_late's close billed:\n%s\nwant:\n%s", got, wantLate)
	}

	if _, err := down(ctx, dsn, filesBefore(t, scheduledPlanChangesVersion), onePlanVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", onePlanVersion-1, err)
	}
	const items = `SELECT string_agg(concat_ws(' | ', s.code, s.livemode, i.plan_id, coalesce(i.pending_plan_id, '-'),
		(SELECT count(*) FROM billing_intervals b WHERE b.subscription_item_id = i.id)), E'\n' ORDER BY s.livemode DESC, s.code)
		FROM subscription_items i JOIN subscriptions s ON s.id = i.subscription_id WHERE i.deleted_at IS NULL`
	const wantItems = `cxl | t | pln_a | - | 1
cxl-2 | t | pln_c | - | 1
gone | t | pln_b | - | 1
hist | t | pln_c | - | 2
late | t | pln_c | - | 2
multi | t | pln_a | - | 1
multi-2 | t | pln_b | - | 1
multi-3 | t | pln_c | - | 1
multi-si_m2 | t | pln_b | pln_d | 1
one | t | pln_a | pln_b | 1
seq | t | pln_c | - | 2
multi | f | pln_a | - | 1
multi-2 | f | pln_b | - | 1`
	if got := onePlanScalar[string](t, db, items); got != wantItems {
		t.Errorf("items after the Down (subscription, mode, plan, pending plan, interval rows):\n%s\nwant:\n%s", got, wantItems)
	}
	if columnExists(t, db, "subscriptions", "plan_id") {
		t.Error("after the Down, subscriptions.plan_id still exists")
	}

	if err := up(ctx, dsn, filesBefore(t, scheduledPlanChangesVersion)); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	const plans = `SELECT string_agg(concat_ws(' | ', code, livemode, coalesce(plan_id, '-'), coalesce(pending_plan_id, '-')), E'\n' ORDER BY livemode DESC, code) FROM subscriptions`
	const wantPlans = `cxl | t | pln_a | -
cxl-2 | t | pln_c | -
gone | t | pln_b | -
hist | t | pln_c | -
late | t | pln_c | -
multi | t | pln_a | -
multi-2 | t | pln_b | -
multi-3 | t | pln_c | -
multi-si_m2 | t | pln_b | pln_d
none | t | - | -
one | t | pln_a | pln_b
seq | t | pln_c | -
multi | f | pln_a | -
multi-2 | f | pln_b | -`
	if got := onePlanScalar[string](t, db, plans); got != wantPlans {
		t.Errorf("plans after the Up again:\n%s\nwant:\n%s", got, wantPlans)
	}
}

// onePlanScalar returns the one value q selects, read with row-level
// security bypassed.
func onePlanScalar[T any](t *testing.T, db *sql.DB, q string) T {
	t.Helper()
	var v T
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		return tx.QueryRow(q).Scan(&v)
	}); err != nil {
		t.Fatalf("%s: %v", oneLine(q), err)
	}
	return v
}

// onePlanRefusedBy runs q in a transaction that is rolled back and returns
// the constraint that refused it, or "" when it went in.
func onePlanRefusedBy(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT set_config('app.bypass_rls', 'on', true), set_config('app.livemode', 'on', true)`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(q)
	if err == nil {
		return ""
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.ConstraintName == "" {
		t.Fatalf("%s: %v, want a constraint violation or success", oneLine(q), err)
	}
	return pg.ConstraintName
}

// columnExists reports whether table has column, in public.
func columnExists(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`, table, column).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}
