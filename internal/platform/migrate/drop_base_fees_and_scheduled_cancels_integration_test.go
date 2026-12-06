package migrate

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// feesAndCancelsVersion is 00271_drop_base_fees_and_scheduled_cancels.sql.
const feesAndCancelsVersion = 271

// feesAndCancelsSeed has these subscriptions:
//   - sub_fee, active, on a plan with a fee;
//   - sub_adv, active, on a plan billed in advance at no fee;
//   - sub_ending, active, with a cancel scheduled;
//   - sub_moved, active, on a plan with no fee since Nov 1, after a plan with
//     a fee: its Oct 1 to Nov 1 period ended and is not billed yet;
//   - sub_free, active, on a plan with neither, with the same plan history
//     as sub_moved but its October billed;
//   - sub_gone, canceled, on a plan with a fee and a cancel still flagged.
//
// Five webhook endpoints: one listing only the removed events,
// one listing "subscription.*", one listing a removed event and another, one
// listing "*", and one listing another event only. It is raw SQL: this
// release has no code that writes a fee or a scheduled cancel.
const feesAndCancelsSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_f', 'Fees', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_1', 'ten_f', 'c1', 'C'), ('cus_2', 'ten_f', 'c2', 'C'), ('cus_3', 'ten_f', 'c3', 'C'), ('cus_4', 'ten_f', 'c4', 'C'),
 ('cus_5', 'ten_f', 'c5', 'C');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, base_amount_cents, base_bill_timing) VALUES
 ('pln_fee', 'ten_f', 'fee', 'Fee', 'USD', 'monthly', 2900, 'in_arrears'),
 ('pln_adv', 'ten_f', 'adv', 'Advance', 'USD', 'monthly', 0, 'in_advance'),
 ('pln_free', 'ten_f', 'free', 'Free', 'USD', 'monthly', 0, 'in_arrears');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, cancel_at_period_end, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_fee', 'ten_f', 'fee', 'F', 'cus_1', 'active', 'pln_fee', false, NULL, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('sub_adv', 'ten_f', 'adv', 'A', 'cus_2', 'active', 'pln_adv', false, NULL, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('sub_ending', 'ten_f', 'ending', 'E', 'cus_3', 'active', 'pln_free', true, NULL, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('sub_free', 'ten_f', 'free', 'R', 'cus_4', 'active', 'pln_free', false, NULL, '2026-08-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z'),
 ('sub_moved', 'ten_f', 'moved', 'M', 'cus_5', 'active', 'pln_free', false, NULL, '2026-08-01Z', '2026-10-01Z', '2026-11-01Z', '2026-11-01Z'),
 ('sub_gone', 'ten_f', 'gone', 'G', 'cus_4', 'canceled', 'pln_fee', true, '2026-10-01Z', '2026-08-01Z', '2026-09-01Z', '2026-10-01Z', '2026-10-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_f', 'sub_moved', 'pln_fee', '2026-08-01Z', '2026-11-01Z', 'test'), ('ten_f', 'sub_moved', 'pln_free', '2026-11-01Z', NULL, 'test'),
 ('ten_f', 'sub_free', 'pln_fee', '2026-08-01Z', '2026-11-01Z', 'test'), ('ten_f', 'sub_free', 'pln_free', '2026-11-01Z', NULL, 'test');
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_only', 'ten_f', 'https://a.test/h', '["subscription.cancel_scheduled", "subscription.cancel_cleared"]', 'x', 'abcd'),
 ('whe_prefix', 'ten_f', 'https://e.test/h', '["subscription.*"]', 'x', 'abcd'),
 ('whe_mixed', 'ten_f', 'https://b.test/h', '["subscription.cancel_cleared", "invoice.paid"]', 'x', 'abcd'),
 ('whe_all', 'ten_f', 'https://c.test/h', '["*"]', 'x', 'abcd'),
 ('whe_other', 'ten_f', 'https://d.test/h', '["subscription.canceled"]', 'x', 'abcd');`

// The upgrade stops while an active subscription is on a plan with a fee or
// billed in advance, has time not billed yet on an earlier plan with a fee,
// or has a cancel scheduled, names each, and changes
// nothing; the upgrade note's query lists the same ones. The note's
// statement for a stopped database clears them, and the upgrade then runs:
// the columns go, the removed events leave every endpoint's list, an endpoint
// that listed only them is switched off, and the others are as they were.
// Down brings the columns back, and Up runs again.
func TestDropBaseFeesAndScheduledCancels_StopsWhileOneBills(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_fees_and_cancels")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	// It stops before 00272, so a refusal added later cannot fail this test.
	upTo271 := filesBefore(t, feesAndCancelsVersion+1)
	execBypass(t, db, feesAndCancelsSeed)
	before := endpointStates(t, db)
	query, statement := noteBlocks(t, "00271")
	var listed []string
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT DISTINCT subscription_id FROM (` + query + `) q`)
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
	slices.Sort(listed)
	if want := []string{"sub_adv", "sub_ending", "sub_fee", "sub_moved"}; !slices.Equal(listed, want) {
		t.Fatalf("the note's query lists %v, want %v", listed, want)
	}

	err := up(ctx, dsn, upTo271)
	if err == nil {
		t.Fatal("the upgrade ran with a fee and a scheduled cancel")
	}
	for _, w := range []string{
		"\n  account ten_f, live mode: subscription fee (sub_fee) is on plan fee (pln_fee), with a base fee of 2900 cents USD billed in arrears",
		"\n  account ten_f, live mode: subscription adv (sub_adv) is on plan adv (pln_adv), with a base fee of 0 cents USD billed in advance",
		"\n  account ten_f, live mode: subscription moved (sub_moved) has time not billed yet on plan fee (pln_fee), with a base fee of 2900 cents USD",
		"\n  account ten_f, live mode: subscription ending (sub_ending) cancels at its period's end, 2026-12-01 00:00 UTC",
		"docs/upgrades.md#migration-00271-base-fees-and-scheduled-cancels-are-removed",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 4 {
		t.Errorf("the error names %d subscriptions, want 4: %v", n, err)
	}
	if !columnExists(t, db, "plans", "base_amount_cents") || !columnExists(t, db, "subscriptions", "cancel_at_period_end") {
		t.Error("the stopped upgrade dropped a column")
	}
	for id, state := range endpointStates(t, db) {
		if state != before[id] {
			t.Errorf("the stopped upgrade changed endpoint %s: %s, was %s", id, state, before[id])
		}
	}

	execBypass(t, db, statement)
	if err := up(ctx, dsn, upTo271); err != nil {
		t.Fatalf("Up with no fee and no scheduled cancel: %v", err)
	}
	for _, c := range [][2]string{{"plans", "base_amount_cents"}, {"plans", "base_bill_timing"}, {"subscriptions", "cancel_at_period_end"}} {
		if columnExists(t, db, c[0], c[1]) {
			t.Errorf("%s.%s is still there", c[0], c[1])
		}
	}
	got := endpointStates(t, db)
	for id, w := range map[string]string{
		"whe_only": `[] off`, "whe_mixed": `["invoice.paid"] active`,
		"whe_prefix": before["whe_prefix"], "whe_all": before["whe_all"], "whe_other": before["whe_other"],
	} {
		if got[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, got[id], w)
		}
	}

	if _, err := down(ctx, dsn, upTo271, feesAndCancelsVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "plans", "base_bill_timing") || !columnExists(t, db, "subscriptions", "cancel_at_period_end") {
		t.Error("Down did not bring the columns back")
	}
	if err := up(ctx, dsn, upTo271); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
