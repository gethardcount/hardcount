-- +goose Up
-- list_unit_cost_cents is the rate a price list last wrote for this cost,
-- or NULL when no list ever wrote it. A cost whose rate differs from it, or
-- that has none, was set by a person, and updating from the list leaves it
-- alone. PUT /v1/provider-costs never sets it.
--
-- Every cost saved before this migration was typed by a person: no list
-- wrote costs. So each keeps NULL, and none is backfilled.
ALTER TABLE provider_cost_rates ADD COLUMN list_unit_cost_cents numeric(22,12);

-- +goose Down
ALTER TABLE provider_cost_rates DROP COLUMN list_unit_cost_cents;
