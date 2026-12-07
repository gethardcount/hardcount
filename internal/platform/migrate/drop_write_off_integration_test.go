package migrate

import (
	"context"
	"testing"
)

// writeOffVersion is 00280_drop_write_off.sql.
const writeOffVersion = 280

// The upgrade note's query lists the endpoints that name
// invoice.marked_uncollectible. The upgrade strips the event from each, and
// switches off one left with none; invoice.* and * stay. Down changes
// nothing and Up runs again.
func TestDropWriteOff_StripsTheEventFromEndpoints(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_drop_write_off")
	ctx := context.Background()
	files := filesBefore(t, writeOffVersion+1)
	if err := up(ctx, dsn, filesBefore(t, writeOffVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_w', 'Write-off', 'active');
INSERT INTO webhook_endpoints (id, tenant_id, url, events, secret_encrypted, secret_last4) VALUES
 ('whe_only', 'ten_w', 'https://a.test/h', '["invoice.marked_uncollectible"]', 'x', 'abcd'),
 ('whe_mixed', 'ten_w', 'https://b.test/h', '["invoice.marked_uncollectible", "invoice.paid"]', 'x', 'abcd'),
 ('whe_family', 'ten_w', 'https://c.test/h', '["invoice.*"]', 'x', 'abcd'),
 ('whe_all', 'ten_w', 'https://d.test/h', '["*"]', 'x', 'abcd');`)

	listed := noteBlock(t, "00280", "To list the endpoints it changes")
	if got := onePlanScalar[string](t, db, `SELECT string_agg(id, ' ' ORDER BY id) FROM (`+listed+`) n`); got != "whe_mixed whe_only" {
		t.Errorf("the note's query lists %q, want whe_mixed whe_only", got)
	}

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	want := map[string]string{
		"whe_only":   "[] off",
		"whe_mixed":  `["invoice.paid"] active`,
		"whe_family": `["invoice.*"] active`,
		"whe_all":    `["*"] active`,
	}
	got := endpointStates(t, db)
	for id, w := range want {
		if got[id] != w {
			t.Errorf("endpoint %s: %s, want %s", id, got[id], w)
		}
	}

	if _, err := down(ctx, dsn, files, writeOffVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
