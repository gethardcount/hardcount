package migrate

import (
	"context"
	"database/sql"
	"testing"
)

// skipInvitesVersion is 00328_skip_queued_invite_emails.sql.
const skipInvitesVersion = 328

// The upgrade ends a queued invite email skipped, in both modes, and takes
// the link out of a queued and a failed one. A sent invite and another type's
// queued email stay as they were. Down and a second Up change nothing.
func TestSkipQueuedInviteEmails(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_skip_invites")
	ctx := context.Background()
	files := filesBefore(t, skipInvitesVersion+1)
	if err := up(ctx, dsn, filesBefore(t, skipInvitesVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_i', 'Invites', 'active');
INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, last_error, effective_at) VALUES
 ('emob_queued', 'ten_i', 'member_invite', '{"to":"a@i.test","invite_url":"https://i.test/accept-invite?token=1"}', 'pending', NULL, now()),
 ('emob_failed', 'ten_i', 'member_invite', '{"to":"a@i.test","invite_url":"https://i.test/accept-invite?token=2"}', 'failed', 'smtp down', now()),
 ('emob_sent', 'ten_i', 'member_invite', '{"to":"a@i.test"}', 'dispatched', NULL, now()),
 ('emob_reset', 'ten_i', 'password_reset', '{"to":"a@i.test","password_reset_url":"https://i.test/r"}', 'pending', NULL, now());
SELECT set_config('app.livemode', 'off', true);
INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, effective_at) VALUES
 ('emob_queued_test', 'ten_i', 'member_invite', '{"to":"a@i.test","invite_url":"https://i.test/accept-invite?token=3"}', 'pending', now());`)

	const removed = "Not sent: emailed team invites were removed in this release."
	want := map[string]string{
		"emob_queued":      `skipped|` + removed + `|{"to": "a@i.test"}`,
		"emob_queued_test": `skipped|` + removed + `|{"to": "a@i.test"}`,
		"emob_failed":      `failed|smtp down|{"to": "a@i.test"}`,
		"emob_sent":        `dispatched||{"to": "a@i.test"}`,
		"emob_reset":       `pending||{"to": "a@i.test", "password_reset_url": "https://i.test/r"}`,
	}
	check := func(when string) {
		t.Helper()
		for id, w := range want {
			var got string
			if err := withBypass(ctx, db, func(tx *sql.Tx) error {
				return tx.QueryRow(`SELECT concat_ws('|', status, COALESCE(last_error, ''), payload) FROM email_outbox WHERE id = $1`, id).Scan(&got)
			}); err != nil {
				t.Fatal(err)
			}
			if got != w {
				t.Errorf("%s: %s is %s, want %s", when, id, got, w)
			}
		}
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	check("after Up")
	if _, err := down(ctx, dsn, files, skipInvitesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Down and Up again")
}
