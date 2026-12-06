-- +goose Up
-- A key's hash has no salt any more (ADR-141): the server finds a key by
-- SHA-256 of the key alone, so a key stored with a salt, made since v0.9.3,
-- can no longer authenticate. Such keys are marked revoked, so the key list
-- says so. No audit row is written: the migration is not a caller. Keys from
-- v0.9.3's setup have an empty salt and are left alone.
SET LOCAL app.bypass_rls = 'on';
UPDATE api_keys SET revoked_at = now() WHERE key_salt <> '' AND revoked_at IS NULL;
ALTER TABLE api_keys DROP CONSTRAINT api_keys_salt_shape_check;
ALTER TABLE api_keys DROP COLUMN key_salt;

-- +goose Down
-- The column comes back empty, as a v0.9.3 key's was. The keys the Up revoked
-- stay revoked: their salt is lost, so nothing can make them work again.
ALTER TABLE api_keys ADD COLUMN key_salt text DEFAULT '' NOT NULL;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_salt_shape_check CHECK (key_salt ~ '^([0-9a-f]{32})?$');
