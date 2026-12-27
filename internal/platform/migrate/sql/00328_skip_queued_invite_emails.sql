-- +goose Up
-- Emailed team invites are gone, and hardcount password-link --add adds a
-- person instead. A queued invite email has no sender now and would retry for
-- two days, so it ends skipped. An unsent one, queued or failed, also loses
-- its link, which opens nothing. member_invitations and its rows stay: the
-- audit log reads the address of an old invite from there.
SET LOCAL app.bypass_rls = 'on';
UPDATE email_outbox
   SET status = CASE status WHEN 'pending' THEN 'skipped' ELSE status END,
       last_error = CASE status WHEN 'pending' THEN 'Not sent: emailed team invites were removed in this release.' ELSE last_error END,
       payload = payload - 'invite_url'
 WHERE email_type = 'member_invite' AND status IN ('pending', 'failed');

-- +goose Down
-- A skipped email stays skipped: its link is gone.
SELECT 1;
