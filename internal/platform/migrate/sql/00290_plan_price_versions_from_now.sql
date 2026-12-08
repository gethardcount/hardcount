-- +goose Up
-- from_now marks a price version written to count from its valid_from inside
-- the periods already running, not only from each subscription's next period
-- (ADR-130 §4, as amended 2026-12-08). A billing reader splits a meter's
-- window at a from_now version's valid_from and prices each part at the
-- version then in force.
--
-- Every version written before this migration took effect at the next pin
-- (a used plan) or sits at '-infinity' (a plan no one has used, where the
-- flag changes nothing), so false is true of every old row. A constant
-- default adds the column without rewriting the table.
ALTER TABLE plan_price_versions ADD COLUMN from_now boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE plan_price_versions DROP COLUMN from_now;
