package migrate

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// The mode rule of the whole schema: a session that has not said whether it
// is test or live reads no row and writes no row. These tests run on the
// migrated schema, so they cover the baseline and every file after it.

// oldModeRule finds policies that read an unset app.livemode as live, the
// rule the schema had before: livemode = (app.livemode IS DISTINCT FROM 'off').
const oldModeRule = `
	SELECT coalesce(string_agg(tablename || '.' || policyname, ' ' ORDER BY tablename), '')
	FROM pg_policies
	WHERE schemaname = 'public'
	  AND (qual LIKE '%IS DISTINCT FROM ''off''%' OR with_check LIKE '%IS DISTINCT FROM ''off''%')`

// No policy reads an unset mode as live. A migration that copies the old
// rule onto a new table turns this red. The test then adds such a policy
// itself and checks the query finds it, so a query that could never match
// does not pass for the wrong reason.
func TestSchema_NoPolicyReadsAnUnsetModeAsLive(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_mode_policies")
	ctx := context.Background()
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("up: %v", err)
	}
	var tables string
	if err := db.QueryRowContext(ctx, oldModeRule).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != "" {
		t.Errorf("policies that read an unset mode as live: %s", tables)
	}

	mustExec(t, db, `CREATE TABLE mode_rule_probe (tenant_id text, livemode boolean)`)
	mustExec(t, db, `ALTER TABLE mode_rule_probe ENABLE ROW LEVEL SECURITY`)
	mustExec(t, db, `CREATE POLICY old_rule ON mode_rule_probe
		USING (livemode = (current_setting('app.livemode', true) IS DISTINCT FROM 'off'))`)
	if err := db.QueryRowContext(ctx, oldModeRule).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != "mode_rule_probe.old_rule" {
		t.Errorf("the query did not find a policy with the old rule: got %q", tables)
	}
}

// insertCustomerWithMode inserts one customer with row-level security
// bypassed. A non-nil mode is set as app.livemode first; nil leaves it
// unset. The INSERT always asks for livemode=true, so a stored false shows
// the trigger overrode it.
func insertCustomerWithMode(ctx context.Context, db *sql.DB, id string, mode *string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT set_config('app.bypass_rls', 'on', true)`); err != nil {
		return err
	}
	if mode != nil {
		if _, err := tx.Exec(`SELECT set_config('app.livemode', $1, true)`, *mode); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO customers (id, tenant_id, external_id, display_name, livemode)
		VALUES ($1, 'ten_lm', $1, $1, true)`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// The set_livemode trigger stamps a row with the session's mode, whatever
// the INSERT asked for, and refuses an insert whose transaction left the
// mode unset or empty. The empty case is a pooled connection: once one
// transaction has set the mode locally, later ones on it read ”.
func TestSchema_TriggerRefusesAnUnsetMode(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_mode_trigger")
	ctx := context.Background()
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("up: %v", err)
	}
	mustExec(t, db, `INSERT INTO tenants (id, name) VALUES ('ten_lm', 'Mode rule')`)
	on, off, empty := "on", "off", ""

	if err := insertCustomerWithMode(ctx, db, "cus_on", &on); err != nil {
		t.Fatalf("insert with mode on: %v", err)
	}
	if err := insertCustomerWithMode(ctx, db, "cus_off", &off); err != nil {
		t.Fatalf("insert with mode off: %v", err)
	}
	var stamped string
	if err := db.QueryRowContext(ctx,
		`SELECT string_agg(id || ':' || livemode::text, ' ' ORDER BY id) FROM customers`).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != "cus_off:false cus_on:true" {
		t.Errorf("stamped rows: got %q, want cus_off:false cus_on:true", stamped)
	}

	const refusal = "needs app.livemode set to on or off"
	for name, mode := range map[string]*string{"unset": nil, "empty": &empty} {
		err := insertCustomerWithMode(ctx, db, "cus_"+name, mode)
		if err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("insert with mode %s: err %v, want the trigger to refuse it", name, err)
		}
	}

	// One connection: a transaction sets the mode locally, then a bypass
	// insert on the same connection does not.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN; SELECT set_config('app.livemode', 'off', true); COMMIT`); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT set_config('app.bypass_rls', 'on', true)`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(`INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_reused', 'ten_lm', 'reused', 'Reused')`)
	_ = tx.Rollback()
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("insert on a reused connection with no mode: err %v, want the trigger to refuse it", err)
	}
}
