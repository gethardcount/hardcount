-- +goose Up
-- A top-up's tax is always ok. A top-up with tax pending could be paid and
-- grant no credit, because the settle refuses tax that is not ok. NOT VALID
-- checks new rows only; 00293 validates the old ones.
ALTER TABLE invoices ADD CONSTRAINT invoices_topup_tax_ok
    CHECK (billing_reason <> 'topup' OR tax_status = 'ok') NOT VALID;

-- +goose Down
ALTER TABLE invoices DROP CONSTRAINT invoices_topup_tax_ok;
