-- A key is now found by its hash, SHA-256 of the key, so the hash gets a
-- unique index. No two keys share a hash: each is 32 random bytes.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS api_keys_key_hash_key;
CREATE UNIQUE INDEX CONCURRENTLY api_keys_key_hash_key ON api_keys (key_hash);
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS api_keys_key_hash_key;
RESET lock_timeout;
