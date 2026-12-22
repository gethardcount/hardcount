-- +goose Up
-- Every row passes the CHECK 00318 added NOT VALID: 00318 moved the
-- processing rows to unknown.
ALTER TABLE invoices VALIDATE CONSTRAINT invoices_payment_status_check;

-- +goose Down
-- Nothing to undo: validating changes no row.
SELECT 1;
