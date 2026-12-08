-- +goose Up
-- latest_from_now_at is the valid_from of the plan's latest from_now price
-- version (ADR-130 §4, amendment 2026-12-08). The price writer sets it
-- with the plan locked FOR UPDATE, in the transaction that writes the
-- versions. A customer create or a move reads it with the plan locked FOR
-- KEY SHARE, so it waits for the writer, and is refused when it is after
-- the new record's start. The usage gate's marks read it too. NULL: the
-- plan has no from_now version.
--
-- The fill reads the versions that exist. Only migration 00290's column
-- marks a version from_now, and v0.12.0 has no such column, so a database
-- upgraded from v0.12.0 gets NULL on every plan. The plans and versions
-- tables force row-level security, so the bypass is turned on for the fill.
ALTER TABLE plans ADD COLUMN latest_from_now_at timestamptz;

SET LOCAL app.bypass_rls = 'on';
UPDATE plans SET latest_from_now_at = m.at
FROM (SELECT p.plan_id, max(v.valid_from) AS at FROM plan_prices p
      JOIN plan_price_versions v ON v.price_id = p.id
      WHERE v.from_now GROUP BY p.plan_id) m
WHERE m.plan_id = plans.id;

-- +goose Down
ALTER TABLE plans DROP COLUMN latest_from_now_at;
