package migrate

import "testing"

// v0110Record is the record a database migrated file by file up to
// v0.11.0 holds: 180 (the baseline before it), then every file to 259.
func v0110Record() []int64 {
	var out []int64
	for v := int64(180); v <= baselineVersion; v++ {
		out = append(out, v)
	}
	return out
}

// decide runs goose only once goose has recorded the baseline, 259,
// refuses tables without that row (a database from a release before
// v0.11.0 among them), and refuses a database a build of Velox made.
// Mutations: decide on the goose table's presence instead (a rolled-back
// baseline, row 0 only, then skips the baseline), decide on any goose row
// instead of 259 (a database before v0.11.0 then runs goose, which runs the
// baseline over its tables), drop the refusal (tables then get the
// baseline), or key the Velox refusal on row 259 (a Velox database, whose
// record starts at 180, then gets the v0.11.0 advice).
func TestDecide(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   state
		want action
	}{
		{"new database", state{}, actBaseline},
		{"goose table with only row 0 (a rolled-back baseline)", state{gooseTable: true}, actBaseline},
		{"goose has 259", state{gooseTable: true, applied: []int64{259}}, actNormal},
		{"goose has 259 and later files", state{gooseTable: true, applied: []int64{259, 260, 261}}, actNormal},
		{"goose has 259 and tables", state{tenantsTable: true, gooseTable: true, applied: []int64{259, 260}}, actNormal},
		{"migrated file by file to v0.11.0", state{tenantsTable: true, gooseTable: true, applied: v0110Record()}, actNormal},
		{"tables, no goose table (Velox 0.8.x, or restored without it)", state{tenantsTable: true}, actRefuse},
		{"tables, goose table with only row 0", state{tenantsTable: true, gooseTable: true}, actRefuse},
		{"a release before v0.11.0: goose rows 180 to 258", state{tenantsTable: true, gooseTable: true, applied: v0110Record()[:79]}, actRefuse},
		{"tables, goose rows but not 259", state{tenantsTable: true, gooseTable: true, applied: []int64{260}}, actRefuse},
		{"made by Velox: goose has 180", state{tenantsTable: true, veloxSchema: true, gooseTable: true, applied: []int64{180, 181}}, actRefuseVelox},
		{"made by Velox, no goose record", state{tenantsTable: true, veloxSchema: true}, actRefuse},
	} {
		if got := decide(tc.st); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}
