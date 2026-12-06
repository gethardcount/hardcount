package migrate

import (
	"cmp"
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
)

// meterAggregationVersion is 00266_drop_meter_aggregation.sql.
const meterAggregationVersion = 266

// meterAggregationSeed is one meter of each aggregation, priced on plans that
// decide whether the upgrade stops, in raw SQL because no release since writes
// an aggregation. Each plan is named after its case, and each active
// subscription's open period is Nov 1 to Dec 1.
//   - sum: the sum meter's, subscribed to.
//   - count: subscribed to.
//   - max: no one is on it. last: only a canceled subscription is.
//   - archived: an archived plan no one is on.
//   - gone: removed on Nov 1. kept: removed on Nov 2, in the open period.
//   - left: removed on Nov 12; sub_moved left the plan on Nov 10.
//   - back: removed on Oct 15 and added back on Oct 20.
//   - twice: that, and removed again on Oct 25. late: that, on Nov 3.
//   - test: a test-mode meter and plan no one is on.
//
// mtr_alone is a max meter with no price.
const meterAggregationSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_a', 'Aggregations', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) SELECT 'cus_' || n, 'ten_a', 'c' || n, 'C' FROM generate_series(1, 9) n;
INSERT INTO meters (id, tenant_id, event_name, name, unit, aggregation) VALUES
 ('mtr_sum', 'ten_a', 'tokens', 'T', 'u', 'sum'), ('mtr_count', 'ten_a', 'calls', 'C', 'u', 'count'),
 ('mtr_max', 'ten_a', 'seats', 'S', 'u', 'max'), ('mtr_last', 'ten_a', 'storage', 'G', 'u', 'last'),
 ('mtr_alone', 'ten_a', 'alone', 'A', 'u', 'max');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, base_amount_cents, base_bill_timing, status)
 SELECT 'pln_' || c, 'ten_a', c, c, 'USD', 'monthly', 0, 'in_arrears', CASE c WHEN 'archived' THEN 'archived' ELSE 'active' END
 FROM unnest(ARRAY['sum', 'count', 'max', 'last', 'archived', 'gone', 'kept', 'left', 'back', 'twice', 'late']) c;
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id)
 SELECT 'prc_' || c, 'ten_a', 'pln_' || c, CASE WHEN c IN ('sum', 'count', 'last') THEN 'mtr_' || c ELSE 'mtr_max' END
 FROM unnest(ARRAY['sum', 'count', 'max', 'last', 'archived', 'gone', 'kept', 'left', 'back', 'twice', 'late']) c;
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, mode, unit_amount_cents)
 SELECT 'ten_a', id, timestamptz '-infinity', 'per_unit', 1 FROM plan_prices
 UNION ALL SELECT 'ten_a', 'prc_' || c, '2026-10-20Z', 'per_unit', 1 FROM unnest(ARRAY['back', 'twice', 'late']) c;
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, removed) VALUES
 ('ten_a', 'prc_gone', '2026-11-01Z', true), ('ten_a', 'prc_kept', '2026-11-02Z', true), ('ten_a', 'prc_left', '2026-11-12Z', true),
 ('ten_a', 'prc_back', '2026-10-15Z', true), ('ten_a', 'prc_twice', '2026-10-15Z', true), ('ten_a', 'prc_late', '2026-10-15Z', true),
 ('ten_a', 'prc_twice', '2026-10-25Z', true), ('ten_a', 'prc_late', '2026-11-03Z', true);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, canceled_at, plan_id, started_at, current_billing_period_start, current_billing_period_end, next_billing_at)
 SELECT 'sub_' || c, 'ten_a', c, c, 'cus_' || n, CASE c WHEN 'last' THEN 'canceled' ELSE 'active' END, CASE c WHEN 'last' THEN timestamptz '2026-11-05Z' END,
   'pln_' || CASE c WHEN 'moved' THEN 'sum' ELSE c END, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'
 FROM unnest(ARRAY['sum', 'count', 'last', 'gone', 'kept', 'moved', 'back', 'twice', 'late']) WITH ORDINALITY AS t(c, n);
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_a', 'sub_moved', 'pln_left', '2026-08-01Z', '2026-11-10Z', 'test'), ('ten_a', 'sub_moved', 'pln_sum', '2026-11-10Z', NULL, 'test');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO meters (id, tenant_id, event_name, name, unit, aggregation) VALUES ('mtr_test', 'ten_a', 'seats', 'S', 'u', 'max');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, base_amount_cents, base_bill_timing) VALUES ('pln_test', 'ten_a', 'test', 'T', 'USD', 'monthly', 0, 'in_arrears');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES ('prc_test', 'ten_a', 'pln_test', 'mtr_test');
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, mode, unit_amount_cents) VALUES ('ten_a', 'prc_test', '-infinity', 'per_unit', 1);`

// The upgrade stops while a meter that does not sum has a price that can still
// make a bill, names the account, the mode, each such meter and plan, and
// changes nothing. The upgrade note's query gives the same ones. Once there is
// none, it runs, with meters that do not sum and have no price, or one that was
// removed before every period in progress. Down brings the column back, and Up
// runs again.
func TestDropMeterAggregation_StopsWhileAPriceCanStillBill(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_meter_aggregation")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, meterAggregationVersion)); err != nil {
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
	exec(meterAggregationSeed)

	note := noteQuery(t)
	noted := func() []string {
		t.Helper()
		var got []string
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT 'account ' || tenant_id || ', ' || mode || ' mode: meter ' || event_name || ' (' || meter_id || ', ' || aggregation || ') on plan ' || plan || ' (' || plan_id || ')'
				FROM (` + note + `) q WHERE stops_upgrade`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					return err
				}
				got = append(got, s)
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("the note's query: %v", err)
		}
		slices.Sort(got)
		return got
	}
	named := map[string]string{
		"count": "live mode: meter calls (mtr_count, count)", "last": "live mode: meter storage (mtr_last, last)", "test": "test mode: meter seats (mtr_test, max)",
	}
	stops := func(plans ...string) {
		t.Helper()
		var want []string
		for _, p := range plans {
			want = append(want, "account ten_a, "+cmp.Or(named[p], "live mode: meter seats (mtr_max, max)")+" on plan "+p+" (pln_"+p+")")
		}
		slices.Sort(want)
		if got := noted(); !slices.Equal(got, want) {
			t.Errorf("the note's query gives %q, want %q", got, want)
		}
		err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion))
		if err == nil {
			t.Fatalf("the upgrade ran, want it stopped by %v", plans)
		}
		for _, w := range want {
			if !strings.Contains(err.Error(), "\n  "+w) {
				t.Errorf("the error does not name %q", w)
			}
		}
		if got := strings.Count(err.Error(), "\n  account "); got != len(want) || !strings.Contains(err.Error(), "docs/upgrades.md#migration-00266-a-meter-sums-its-events") {
			t.Errorf("%d prices named, want %d and the upgrade note: %v", got, len(want), err)
		}
		if !columnExists(t, db, "meters", "aggregation") {
			t.Error("the stopped upgrade dropped the column")
		}
	}
	remove := func(plans ...string) {
		t.Helper()
		for _, p := range plans {
			live := "on"
			if p == "test" {
				live = "off"
			}
			exec(`SELECT set_config('app.livemode', '` + live + `', true);
				INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, removed) VALUES ('ten_a', 'prc_` + p + `', now(), true)`)
		}
	}
	stops("count", "max", "last", "archived", "kept", "left", "back", "late", "test")
	remove("max", "last", "archived", "test") // no one's period bills these
	stops("count", "kept", "left", "back", "late")
	remove("count", "back") // a period in progress still does
	stops("count", "kept", "left", "back", "late")
	exec(`UPDATE subscriptions SET status = 'canceled', canceled_at = '2026-11-20Z' WHERE id IN ('sub_count', 'sub_moved')`)
	stops("kept", "back", "late")
	exec(`UPDATE subscriptions SET current_billing_period_start = '2027-01-01Z', current_billing_period_end = '2027-02-01Z', next_billing_at = '2027-02-01Z' WHERE id IN ('sub_kept', 'sub_back', 'sub_late')`)

	if got := noted(); got != nil {
		t.Errorf("the note's query gives %q, want none", got)
	}
	if n := onePlanScalar[int](t, db, `SELECT count(*) FROM (`+note+`) q`); n != 12 {
		t.Errorf("the note's query lists %d rows, want 12: each price of a meter that does not sum, and the meter with none", n)
	}
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("with no such price: %v", err)
	}
	if columnExists(t, db, "meters", "aggregation") {
		t.Error("after the Up, meters.aggregation still exists")
	}
	if _, err := down(ctx, dsn, filesBefore(t, feesAndCancelsVersion), meterAggregationVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanScalar[string](t, db, `SELECT string_agg(DISTINCT aggregation, ' ') FROM meters`); got != "sum" {
		t.Errorf("aggregations after the Down: %s, want sum", got)
	}
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}

// noteQuery is the query of the upgrade note of 00266, without its SET line
// and its semicolon.
func noteQuery(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile("../../../docs/upgrades.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(page), "### Migration 00266")
	_, query, sqlFound := strings.Cut(section, "```sql\nSET app.bypass_rls = 'on';\n")
	query, _, ends := strings.Cut(query, ";\n```")
	if !found || !sqlFound || !ends {
		t.Fatal("docs/upgrades.md has no query under Migration 00266")
	}
	return query
}
