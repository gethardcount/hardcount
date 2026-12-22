-- +goose Up
-- origin told a backfill from other usage. The backfill route is gone, so
-- every event arrives the same way. Its check goes with the column.
ALTER TABLE usage_events DROP COLUMN origin;

-- +goose Down
-- Every event comes back as 'api': which ones were backfills is not kept.
ALTER TABLE usage_events ADD COLUMN origin text DEFAULT 'api'::text NOT NULL
    CONSTRAINT usage_events_origin_check CHECK (origin = ANY (ARRAY['api'::text, 'backfill'::text]));
