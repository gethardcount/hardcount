package migrate

import (
	"reflect"
	"testing"
	"time"
)

var planFiles = []PlanFile{
	{Version: 259, Name: baselineName},
	{Version: 260, Name: "00260_usage_rollup_index.sql", NoTx: true},
	{Version: 261, Name: "00261_add_invoice_memo.sql"},
}

// planFor reads the state against the files this binary ships. A database
// migrated file by file to v0.11.0 holds rows 180 to 258 that no file
// ships: the baseline holds them, so they do not make it ahead. Mutation:
// count every unshipped row as ahead; that database then reads as ahead,
// the boot check only warns, and status lists no migration to apply.
func TestPlanFor(t *testing.T) {
	cases := []struct {
		name     string
		st       state
		state    PlanState
		database int64
		pending  []int64
		ahead    []int64
	}{
		{"empty", state{}, PlanEmpty, 0, []int64{259, 260, 261}, nil},
		{"behind", state{gooseTable: true, applied: []int64{259}}, PlanBehind, 259, []int64{260, 261}, nil},
		{"behind by one", state{gooseTable: true, applied: []int64{259, 260}}, PlanBehind, 260, []int64{261}, nil},
		{"up to date", state{gooseTable: true, applied: []int64{259, 260, 261}}, PlanUpToDate, 261, nil, nil},
		{"ahead", state{gooseTable: true, applied: []int64{259, 260, 261, 262, 263}}, PlanAhead, 263, nil, []int64{262, 263}},
		{"migrated file by file to v0.11.0", state{tenantsTable: true, gooseTable: true, applied: v0110Record()}, PlanBehind, 259, []int64{260, 261}, nil},
		{"file by file to v0.11.0, then up to date", state{tenantsTable: true, gooseTable: true, applied: append(v0110Record(), 260, 261)}, PlanUpToDate, 261, nil, nil},
		{"rolled-back baseline: row 0 only", state{gooseTable: true}, PlanEmpty, 0, []int64{259, 260, 261}, nil},
		{"tables, no record", state{tenantsTable: true}, PlanUnrecorded, 0, nil, nil},
		{"tables, goose row 0 only", state{tenantsTable: true, gooseTable: true}, PlanUnrecorded, 0, nil, nil},
		{"a release before v0.11.0", state{tenantsTable: true, gooseTable: true, applied: v0110Record()[:79]}, PlanUnrecorded, 258, nil, nil},
		{"made by Velox", state{tenantsTable: true, veloxSchema: true, gooseTable: true, applied: []int64{180, 181}}, PlanVelox, 181, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := planFor(tc.st, planFiles)
			if p.State != tc.state || p.Database != tc.database || p.Latest != 261 {
				t.Fatalf("got state %q database %d latest %d, want %q %d 261", p.State, p.Database, p.Latest, tc.state, tc.database)
			}
			var pending, ahead []int64
			for _, f := range p.Pending {
				pending = append(pending, f.Version)
			}
			for _, a := range p.Ahead {
				ahead = append(ahead, a.Version)
			}
			if !reflect.DeepEqual(pending, tc.pending) || !reflect.DeepEqual(ahead, tc.ahead) {
				t.Fatalf("pending %v ahead %v, want %v %v", pending, ahead, tc.pending, tc.ahead)
			}
		})
	}
}

func TestFormatPlan(t *testing.T) {
	cases := []struct {
		name string
		plan Plan
		want string
	}{
		{
			name: "behind, with an index build",
			plan: Plan{State: PlanBehind, Database: 259, Latest: 261, Pending: planFiles[1:]},
			want: `database:     259 (goose_db_version)
this release: 261 (hardcount v0.9.1)
state:        behind, 2 migrations to apply
  00260_usage_rollup_index.sql             no transaction (index build)
  00261_add_invoice_memo.sql
running now:  no
next: take a backup, then run "hardcount migrate". A server started with RUN_MIGRATIONS_ON_BOOT=true runs it as it starts.
`,
		},
		{
			name: "empty",
			plan: Plan{State: PlanEmpty, Latest: 259, Pending: planFiles[:1]},
			want: `database:     empty
this release: 259 (hardcount v0.9.1)
state:        empty, 1 migration to apply
  00259 baseline
running now:  no
next: take a backup, then run "hardcount migrate". A server started with RUN_MIGRATIONS_ON_BOOT=true runs it as it starts.
`,
		},
		{
			name: "no migration record",
			plan: Plan{State: PlanUnrecorded, Latest: 261},
			want: `database:     tables, no migration record
this release: 261 (hardcount v0.9.1)
state:        no migration record, hardcount migrate will not run
running now:  no
next: restore the backup together with its migration table, or use an empty database. Upgrading from Velox 0.8.x is not supported; install fresh. Steps: docs/ops/runbook/migration-failed-midway.md
`,
		},
		{
			name: "a record from a release before v0.11.0",
			plan: Plan{State: PlanUnrecorded, Database: 237, Latest: 261},
			want: `database:     tables, a record that stops at migration 237, from a Hardcount release before v0.11.0
this release: 261 (hardcount v0.9.1)
state:        no migration record, hardcount migrate will not run
running now:  no
next: upgrade it to v0.11.0 first, then to this release. Steps: docs/ops/runbook/migration-failed-midway.md
`,
		},
		{
			name: "a record from a newer release",
			plan: Plan{State: PlanUnrecorded, Database: 300, Latest: 261},
			want: `database:     tables, a record at migration 300, above this release's: a newer release made it
this release: 261 (hardcount v0.9.1)
state:        no migration record, hardcount migrate will not run
running now:  no
next: run the release that made it, or restore the backup taken before the upgrade. Steps: docs/ops/runbook/migration-failed-midway.md
`,
		},
		{
			name: "made by Velox",
			plan: Plan{State: PlanVelox, Database: 261, Latest: 261},
			want: `database:     made by Velox (new rows get vlx_ ids)
this release: 261 (hardcount v0.9.1)
state:        made by Velox, hardcount migrate will not run
running now:  no
next: install fresh on an empty database; Hardcount does not take over a Velox database. Steps: docs/ops/runbook/migration-failed-midway.md#the-database-was-made-by-velox
`,
		},
		{
			name: "up to date, a migration running",
			plan: Plan{State: PlanUpToDate, Database: 261, Latest: 261, Running: "yes, pid 4242 (hardcount-migrate)"},
			want: `database:     261 (goose_db_version)
this release: 261 (hardcount v0.9.1)
state:        up to date, nothing to apply
running now:  yes, pid 4242 (hardcount-migrate)
`,
		},
		{
			name: "ahead",
			plan: Plan{State: PlanAhead, Database: 262, Latest: 261, Ahead: []PlanVersion{{262, time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)}}},
			want: `database:     262 (goose_db_version)
this release: 261 (hardcount v0.9.1)
state:        ahead, the database has migrations this release does not ship
  00262   applied 2026-11-02 09:30:00 UTC
running now:  no
next: this binary is older than the database; to go back, restore the backup taken before the upgrade
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatPlan(tc.plan, "v0.9.1"); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
