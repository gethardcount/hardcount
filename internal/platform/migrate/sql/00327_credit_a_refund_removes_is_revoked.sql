-- +goose Up
-- One word, "revoked", for the credit a credit note removes from a top-up's
-- grant. The columns, the ledger entries' reason and the webhook event said
-- "retired"; the API fields said "retired" up to v0.15.0 and "taken back"
-- after it. No amount changes, and the text of old ledger entries stays.
-- These tables force row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

ALTER TABLE credit_notes RENAME COLUMN commit_retired_cents TO revoked_credit_cents;
ALTER TABLE customer_credit_ledger RENAME COLUMN cn_retired_cents TO revoked_cents;

UPDATE customer_credit_ledger
   SET metadata = jsonb_set(metadata, '{reason}', '"credit_revoked"')
 WHERE metadata->>'reason' = 'commit_refund_retire';

-- An endpoint that lists the event by name would stop getting it.
UPDATE webhook_endpoints
   SET events = (SELECT jsonb_agg(CASE WHEN e = '"credit.commit_retired"' THEN '"credit.revoked"' ELSE e END ORDER BY n)
                   FROM jsonb_array_elements(events) WITH ORDINALITY AS x(e, n)),
       updated_at = now()
 WHERE events ? 'credit.commit_retired';

-- Stored credit events, sent or not: a send, a retry and a replay match the
-- endpoints by the event's name and post the stored body, so both change. In
-- the body only keys match, since a quote inside a value is escaped.
UPDATE webhook_outbox
   SET event_type = CASE event_type WHEN 'credit.commit_retired' THEN 'credit.revoked' ELSE event_type END,
       payload = regexp_replace(regexp_replace(payload::text,
           '"total_(retired|taken_back)":', '"total_revoked":', 'g'),
           '"retired_cents":', '"revoked_cents":', 'g')::jsonb
 WHERE event_type LIKE 'credit.%';
UPDATE webhook_events
   SET event_type = CASE event_type WHEN 'credit.commit_retired' THEN 'credit.revoked' ELSE event_type END,
       payload = regexp_replace(regexp_replace(payload::text,
           '"total_(retired|taken_back)":', '"total_revoked":', 'g'),
           '"retired_cents":', '"revoked_cents":', 'g')::jsonb
 WHERE event_type LIKE 'credit.%';

-- A credit-note email reads this key when it is sent. Without it, a refund's
-- email would say the amount was credited.
UPDATE email_outbox
   SET payload = (payload - 'credit_taken_back_cents') || jsonb_build_object('revoked_credit_cents', payload->'credit_taken_back_cents')
 WHERE payload ? 'credit_taken_back_cents';

-- +goose Down
-- The credit balance in stored events goes back to v0.15.0's total_retired.
SET LOCAL app.bypass_rls = 'on';
UPDATE email_outbox
   SET payload = (payload - 'revoked_credit_cents') || jsonb_build_object('credit_taken_back_cents', payload->'revoked_credit_cents')
 WHERE payload ? 'revoked_credit_cents';
UPDATE webhook_events
   SET event_type = CASE event_type WHEN 'credit.revoked' THEN 'credit.commit_retired' ELSE event_type END,
       payload = replace(replace(payload::text, '"total_revoked":', '"total_retired":'), '"revoked_cents":', '"retired_cents":')::jsonb
 WHERE event_type LIKE 'credit.%';
UPDATE webhook_outbox
   SET event_type = CASE event_type WHEN 'credit.revoked' THEN 'credit.commit_retired' ELSE event_type END,
       payload = replace(replace(payload::text, '"total_revoked":', '"total_retired":'), '"revoked_cents":', '"retired_cents":')::jsonb
 WHERE event_type LIKE 'credit.%';
UPDATE webhook_endpoints
   SET events = (SELECT jsonb_agg(CASE WHEN e = '"credit.revoked"' THEN '"credit.commit_retired"' ELSE e END ORDER BY n)
                   FROM jsonb_array_elements(events) WITH ORDINALITY AS x(e, n)),
       updated_at = now()
 WHERE events ? 'credit.revoked';
UPDATE customer_credit_ledger
   SET metadata = jsonb_set(metadata, '{reason}', '"commit_refund_retire"')
 WHERE metadata->>'reason' = 'credit_revoked';
ALTER TABLE customer_credit_ledger RENAME COLUMN revoked_cents TO cn_retired_cents;
ALTER TABLE credit_notes RENAME COLUMN revoked_credit_cents TO commit_retired_cents;
