-- +goose Up
-- usage_events.ingested_at is when the row was written, by the database's
-- clock: the column's default. The hourly usage.unpriced webhook reports by
-- it (usage/unpriced_report.go). timestamp is the event's own time, which a
-- backfill or a late sender sets days back. The default is set in a second
-- statement so that rows from before keep NULL: their arrival is unknown,
-- and one statement would give each of them the time of the upgrade. No
-- report reads a NULL.
ALTER TABLE usage_events ADD COLUMN ingested_at TIMESTAMPTZ;
ALTER TABLE usage_events ALTER COLUMN ingested_at SET DEFAULT now();

-- +goose Down
ALTER TABLE usage_events DROP COLUMN ingested_at;
