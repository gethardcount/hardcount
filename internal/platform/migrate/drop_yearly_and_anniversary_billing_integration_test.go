package migrate

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// yearlyVersion is 00272_drop_yearly_and_anniversary_billing.sql.
const yearlyVersion = 272

// yearlySeed has these subscriptions:
//   - sub_year, active, on a yearly plan, its year ending 2027-03-01;
//   - sub_anniv, active, on a monthly plan, billed on the day it started;
//   - sub_gone, canceled, on the yearly plan.
//
// A second yearly plan has no subscription. It is raw SQL: this release has
// no code that writes a yearly plan or an anniversary subscription.
const yearlySeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_y', 'Yearly', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_1', 'ten_y', 'c1', 'C'), ('cus_2', 'ten_y', 'c2', 'C'), ('cus_3', 'ten_y', 'c3', 'C');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval) VALUES
 ('pln_year', 'ten_y', 'year', 'Year', 'USD', 'yearly'),
 ('pln_spare', 'ten_y', 'spare', 'Spare', 'USD', 'yearly'),
 ('pln_month', 'ten_y', 'month', 'Month', 'USD', 'monthly');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, billing_time, billing_anchor_day, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_year', 'ten_y', 'year', 'Y', 'cus_1', 'active', 'pln_year', 'calendar', 0, NULL, '2026-03-01Z', '2026-03-01Z', '2027-03-01Z', '2027-03-01Z'),
 ('sub_anniv', 'ten_y', 'anniv', 'A', 'cus_2', 'active', 'pln_month', 'anniversary', 18, NULL, '2026-06-18Z', '2026-11-18Z', '2026-12-18Z', '2026-12-18Z'),
 ('sub_gone', 'ten_y', 'gone', 'G', 'cus_3', 'canceled', 'pln_year', 'calendar', 0, '2026-10-01Z', '2026-03-01Z', '2026-03-01Z', '2026-10-01Z', '2026-10-01Z');`

// The upgrade stops while an active subscription is on a yearly plan, names
// it, and changes nothing; the upgrade note's query lists the same one. An
// anniversary subscription, a canceled one and a yearly plan with no
// subscription do not stop it. The note's statement for a stopped database
// lets the upgrade run, and the columns go. Down brings them back, and Up
// runs again.
func TestDropYearlyAndAnniversary_StopsWhileOneIsOnAYearlyPlan(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_yearly_and_anniversary")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, yearlyVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, yearlySeed)
	query, statement := noteBlocks(t, "00272")
	var listed []string
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT subscription_id FROM (` + query + `) q`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			listed = append(listed, id)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub_year"}; !slices.Equal(listed, want) {
		t.Fatalf("the note's query lists %v, want %v", listed, want)
	}

	err := up(ctx, dsn, filesBefore(t, overridesVersion))
	if err == nil {
		t.Fatal("the upgrade ran with a subscription on a yearly plan")
	}
	for _, w := range []string{
		"\n  account ten_y, live mode: subscription year (sub_year) is on yearly plan year (pln_year), its year ending 2027-03-01 00:00 UTC",
		"docs/upgrades.md#migration-00272-yearly-plans-and-anniversary-billing-are-removed",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 1 {
		t.Errorf("the error names %d subscriptions, want 1: %v", n, err)
	}
	removed := [][2]string{{"plans", "billing_interval"}, {"subscriptions", "billing_time"}, {"subscriptions", "billing_anchor_day"}}
	for _, c := range removed {
		if !columnExists(t, db, c[0], c[1]) {
			t.Errorf("the stopped upgrade dropped %s.%s", c[0], c[1])
		}
	}

	execBypass(t, db, statement)
	if err := up(ctx, dsn, filesBefore(t, overridesVersion)); err != nil {
		t.Fatalf("Up with no yearly plan: %v", err)
	}
	for _, c := range removed {
		if columnExists(t, db, c[0], c[1]) {
			t.Errorf("%s.%s is still there", c[0], c[1])
		}
	}

	if _, err := down(ctx, dsn, filesBefore(t, overridesVersion), yearlyVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	for _, c := range removed {
		if !columnExists(t, db, c[0], c[1]) {
			t.Errorf("Down did not bring %s.%s back", c[0], c[1])
		}
	}
	if err := up(ctx, dsn, filesBefore(t, overridesVersion)); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
