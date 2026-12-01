-- +goose Up
-- Whether the gate (GET /v1/gate) refuses the customer when their credit is
-- used up. FALSE for the customers there are, so an upgrade stops no one; a new
-- customer gets TRUE from the server.
ALTER TABLE customers ADD COLUMN stop_when_credit_runs_out BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE customers DROP COLUMN stop_when_credit_runs_out;
