package migrate

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"
)

// apiKeySaltVersion is 00269_drop_api_keys_key_salt.sql.
const apiKeySaltVersion = 269

// The upgrade marks every unrevoked key stored with a salt revoked, in both
// modes, as the migration's role under row-level security. It leaves a key
// with no salt and a key already revoked as they were. Down brings the column
// back, the keys stay revoked, and Up runs again.
func TestDropAPIKeySalt_RevokesTheSaltedKeys(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_api_key_salt")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, apiKeySaltVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	// Raw SQL: no release since writes a salt, and none writes an unsalted key.
	salt, hash := "'"+strings.Repeat("ab", 16)+"'", func(c string) string { return "'" + strings.Repeat(c, 64) + "'" }
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO tenants (id, name, status) VALUES ('ten_k', 'Keys', 'active')`,
			`INSERT INTO api_keys (id, key_prefix, key_hash, key_salt, key_type, name, tenant_id) VALUES
			 ('key_salted', 'hc_secret_live_aaaaaaaaaaaa', ` + hash("1") + `, ` + salt + `, 'secret', 'Salted', 'ten_k'),
			 ('key_setup', 'hc_secret_live_bbbbbbbbbbbb', ` + hash("2") + `, '', 'secret', 'Setup', 'ten_k')`,
			`INSERT INTO api_keys (id, key_prefix, key_hash, key_salt, key_type, name, tenant_id, revoked_at) VALUES
			 ('key_revoked', 'hc_ingest_live_cccccccccccc', ` + hash("3") + `, ` + salt + `, 'ingest', 'Revoked', 'ten_k', '2026-01-02Z')`,
			`SELECT set_config('app.livemode', 'off', true)`,
			`INSERT INTO api_keys (id, key_prefix, key_hash, key_salt, key_type, name, tenant_id) VALUES
			 ('key_test', 'hc_secret_test_dddddddddddd', ` + hash("4") + `, ` + salt + `, 'secret', 'Test', 'ten_k')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	revoked := func() map[string]string {
		t.Helper()
		got := map[string]string{}
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT id, CASE WHEN revoked_at IS NULL THEN 'active' WHEN revoked_at = '2026-01-02Z' THEN 'as before' ELSE 'revoked' END FROM api_keys`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id, state string
				if err := rows.Scan(&id, &state); err != nil {
					return err
				}
				got[id] = state
			}
			return rows.Err()
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := map[string]string{"key_salted": "revoked", "key_test": "revoked", "key_setup": "active", "key_revoked": "as before"}
	check := func(when string) {
		t.Helper()
		got := revoked()
		for id, w := range want {
			if got[id] != w {
				t.Errorf("%s: %s is %s, want %s", when, id, got[id], w)
			}
		}
	}

	// The Up runs as a role that owns api_keys and is no superuser, as on a
	// managed Postgres: row-level security, forced on the table, applies to
	// it, so the UPDATE finds the keys only with the bypass it sets.
	owner := ownerRole(t, ctx, db, dsn)
	// Through 00269 only: the owner role holds api_keys, not the tables later
	// migrations change.
	if err := up(ctx, owner, filesBefore(t, apiKeySaltVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}
	check("after Up")
	if columnExists(t, db, "api_keys", "key_salt") {
		t.Error("key_salt is still there")
	}
	if _, err := down(ctx, dsn, filesBefore(t, feesAndCancelsVersion), apiKeySaltVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	check("after Down")
	if err := up(ctx, dsn, filesBefore(t, feesAndCancelsVersion)); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Up again")
}

// ownerRole makes a login role that is no superuser and has no BYPASSRLS,
// gives it api_keys and the migration record, and returns a DSN for it. The
// role goes when the test ends, after the table is given back.
func ownerRole(t *testing.T, ctx context.Context, db *sql.DB, dsn string) string {
	t.Helper()
	const role = "hardcount_test_api_key_salt_owner"
	for _, q := range []string{
		`DROP ROLE IF EXISTS ` + role,
		`CREATE ROLE ` + role + ` LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD 'salt-owner'`,
		`GRANT USAGE, CREATE ON SCHEMA public TO ` + role,
		`GRANT ALL ON public.goose_db_version TO ` + role,
		`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO ` + role,
		`ALTER TABLE api_keys OWNER TO ` + role,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`ALTER TABLE api_keys OWNER TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			if _, err := db.ExecContext(context.Background(), q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "salt-owner")
	return u.String()
}
