package migrate

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
)

// meterAggregationVersion is 00266_drop_meter_aggregation.sql.
const meterAggregationVersion = 266

// meterAggregationSeed is one meter of each aggregation, each priced on a plan
// of its own, and the subscriptions that decide whether the upgrade stops, in
// raw SQL because no release since writes an aggregation. Every open period is
// Nov 1 to Dec 1.
//   - pln_sum, the sum meter's: an active subscription.
//   - pln_count: an active subscription.
//   - pln_max: no subscription but a scheduled plan change of sub_sum's.
//   - pln_last: only a canceled subscription.
//   - pln_gone: the last meter's price, removed on Nov 1: an active
//     subscription, whose period in progress bills it no more.
//   - pln_kept: the last meter's price, removed on Nov 2: an active
//     subscription, whose period in progress still bills it.
//   - pln_left: the max meter's price: sub_moved was on it until Nov 10 of its
//     period in progress, and is on pln_sum now.
//   - mtr_alone: a max meter with no price.
const meterAggregationSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_a', 'Aggregations', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) SELECT 'cus_' || n, 'ten_a', 'c' || n, 'C' FROM generate_series(1, 6) n;
INSERT INTO meters (id, tenant_id, event_name, name, unit, aggregation) VALUES
 ('mtr_sum', 'ten_a', 'tokens', 'T', 'u', 'sum'), ('mtr_count', 'ten_a', 'calls', 'C', 'u', 'count'),
 ('mtr_max', 'ten_a', 'seats', 'S', 'u', 'max'), ('mtr_last', 'ten_a', 'storage', 'G', 'u', 'last'),
 ('mtr_alone', 'ten_a', 'alone', 'A', 'u', 'max');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, base_amount_cents, base_bill_timing)
 SELECT 'pln_' || c, 'ten_a', c, c, 'USD', 'monthly', 0, 'in_arrears' FROM unnest(ARRAY['sum', 'count', 'max', 'last', 'gone', 'kept', 'left']) c;
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES
 ('prc_sum', 'ten_a', 'pln_sum', 'mtr_sum'), ('prc_count', 'ten_a', 'pln_count', 'mtr_count'),
 ('prc_max', 'ten_a', 'pln_max', 'mtr_max'), ('prc_last', 'ten_a', 'pln_last', 'mtr_last'),
 ('prc_gone', 'ten_a', 'pln_gone', 'mtr_last'), ('prc_kept', 'ten_a', 'pln_kept', 'mtr_last'),
 ('prc_left', 'ten_a', 'pln_left', 'mtr_max');
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, mode, unit_amount_cents)
 SELECT 'ten_a', id, '-infinity', 'per_unit', 1 FROM plan_prices;
INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, removed) VALUES
 ('ten_a', 'prc_gone', '2026-11-01Z', true), ('ten_a', 'prc_kept', '2026-11-02Z', true);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, canceled_at, plan_id, started_at, current_billing_period_start, current_billing_period_end, next_billing_at)
 SELECT 'sub_' || c, 'ten_a', c, c, 'cus_' || n, CASE c WHEN 'last' THEN 'canceled' ELSE 'active' END, CASE c WHEN 'last' THEN timestamptz '2026-11-05Z' END,
   'pln_' || CASE c WHEN 'moved' THEN 'sum' ELSE c END, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'
 FROM unnest(ARRAY['sum', 'count', 'last', 'gone', 'kept', 'moved']) WITH ORDINALITY AS t(c, n);
UPDATE subscriptions SET pending_plan_id = 'pln_max', pending_plan_effective_at = '2026-12-01Z' WHERE id = 'sub_sum';
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_a', 'sub_moved', 'pln_left', '2026-08-01Z', '2026-11-10Z', 'test'), ('ten_a', 'sub_moved', 'pln_sum', '2026-11-10Z', NULL, 'test');`

// The upgrade stops while a meter that does not sum has a price an active
// subscription bills, names each such meter and plan, and changes nothing. The
// upgrade note's query gives the same ones as billed.
// Once none does, it runs: other meters that do not sum, with no price, or
// with one no active subscription bills any more, do not stop it. Down brings
// the column back, and Up runs again.
func TestDropMeterAggregation_StopsWhileOneIsBilled(t *testing.T) {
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
	billed := func() []string {
		t.Helper()
		var got []string
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT event_name || ' (' || meter_id || ', ' || aggregation || ') on plan ' || plan || ' (' || plan_id || ')' FROM (` + note + `) q WHERE billed_by > 0`)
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
	stops := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := billed(); !slices.Equal(got, want) {
			t.Errorf("the note's query gives as billed %q, want %q", got, want)
		}
		err := up(ctx, dsn, migrationFiles())
		if err == nil {
			t.Fatalf("the upgrade ran, want it stopped by %v", want)
		}
		got := strings.Count(err.Error(), "\n  meter ")
		for _, w := range want {
			if !strings.Contains(err.Error(), "\n  meter "+w) {
				t.Errorf("the error does not name %q", w)
			}
		}
		if got != len(want) || !strings.Contains(err.Error(), "docs/upgrades.md#migration-00266-a-meter-sums-its-events") {
			t.Errorf("%d meters named, want %d and the upgrade note: %v", got, len(want), err)
		}
		if !columnExists(t, db, "meters", "aggregation") {
			t.Error("the stopped upgrade dropped the column")
		}
	}
	calls := "calls (mtr_count, count) on plan count (pln_count)"
	seats := "seats (mtr_max, max) on plan max (pln_max)"
	left := "seats (mtr_max, max) on plan left (pln_left)"
	storage := "storage (mtr_last, last) on plan kept (pln_kept)"
	stops(calls, seats, left, storage)
	exec(`UPDATE subscriptions SET status = 'canceled', canceled_at = '2026-11-20Z' WHERE id IN ('sub_count', 'sub_moved')`)
	stops(seats, storage)
	exec(`UPDATE subscriptions SET pending_plan_id = NULL, pending_plan_effective_at = NULL WHERE id = 'sub_sum'`)
	stops(storage)
	exec(`UPDATE subscriptions SET current_billing_period_start = '2026-12-01Z', current_billing_period_end = '2027-01-01Z', next_billing_at = '2027-01-01Z' WHERE id = 'sub_kept'`)

	if got := billed(); got != nil {
		t.Errorf("the note's query gives as billed %q, want none", got)
	}
	if n := onePlanScalar[int](t, db, `SELECT count(*) FROM (`+note+`) q`); n != 7 {
		t.Errorf("the note's query lists %d rows, want 7: each price of a meter that does not sum, and the one with none", n)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("with no such meter billed: %v", err)
	}
	if columnExists(t, db, "meters", "aggregation") {
		t.Error("after the Up, meters.aggregation still exists")
	}
	if _, err := down(ctx, dsn, migrationFiles(), meterAggregationVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanScalar[string](t, db, `SELECT string_agg(DISTINCT aggregation, ' ') FROM meters`); got != "sum" {
		t.Errorf("aggregations after the Down: %s, want sum", got)
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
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
