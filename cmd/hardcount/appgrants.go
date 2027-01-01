package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// appTableNeeds lists the tables where the app role holds less than full
// read-write by design (the 00259 baseline's grants): the audit log is
// append-only, lease rows are never deleted, and leader_status is read-only.
// The restore marker is read-only too: only the owner role writes it. Every
// other table needs SELECT, INSERT, UPDATE and DELETE.
var appTableNeeds = map[string][]string{
	"audit_log":       {"SELECT", "INSERT"},
	"leader_leases":   {"SELECT", "INSERT", "UPDATE"},
	"leader_status":   {"SELECT"},
	"restore_catchup": {"SELECT"},
}

var fullTableNeeds = []string{"SELECT", "INSERT", "UPDATE", "DELETE"}

// missingAppGrants returns the rights that the pool's role lacks on the tables
// and sequences in public, as GRANT statements. They come from docker/init.sql
// or deploy/compose/postgres-init.sh. Without this check, a server on a
// database without them would start, and then its requests would fail.
//
// Partitions are read through their parent, and goose's table belongs to the
// migrations, so neither is checked.
func missingAppGrants(ctx context.Context, pool *sql.DB) (role string, missing []string, err error) {
	if err := pool.QueryRowContext(ctx, `SELECT current_user`).Scan(&role); err != nil {
		return "", nil, err
	}
	rows, err := pool.QueryContext(ctx, `
		SELECT c.relname, c.relkind = 'S',
		       has_table_privilege(c.oid, 'SELECT'), has_table_privilege(c.oid, 'INSERT'),
		       has_table_privilege(c.oid, 'UPDATE'), has_table_privilege(c.oid, 'DELETE'),
		       c.relkind = 'S' AND has_sequence_privilege(c.oid, 'USAGE')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'S')
		  AND NOT c.relispartition
		  AND c.relname NOT IN ('goose_db_version', 'goose_db_version_id_seq')
		ORDER BY c.relname`)
	if err != nil {
		return role, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			name               string
			isSeq              bool
			sel, ins, upd, del bool
			usage              bool
		)
		if err := rows.Scan(&name, &isSeq, &sel, &ins, &upd, &del, &usage); err != nil {
			return role, nil, err
		}
		if isSeq {
			if !usage {
				missing = append(missing, fmt.Sprintf("GRANT USAGE ON SEQUENCE public.%s TO %s", name, role))
			}
			continue
		}
		have := map[string]bool{"SELECT": sel, "INSERT": ins, "UPDATE": upd, "DELETE": del}
		needs, ok := appTableNeeds[name]
		if !ok {
			needs = fullTableNeeds
		}
		var lack []string
		for _, p := range needs {
			if !have[p] {
				lack = append(lack, p)
			}
		}
		if len(lack) > 0 {
			missing = append(missing, fmt.Sprintf("GRANT %s ON public.%s TO %s", strings.Join(lack, ", "), name, role))
		}
	}
	return role, missing, rows.Err()
}
