-- +goose Up
-- Every row passes invoices_topup_tax_ok, which 00292 added NOT VALID. Every
-- release that makes a top-up (v0.11.0 on) creates it with tax ok, and none
-- writes its tax again: the tax retry admits only a draft with tax pending or
-- with a tax calculation, which a top-up never has, and finalize refuses an
-- unpaid top-up before it computes tax. The top-ups 00251 (v0.11.0) made of
-- older invoices are all paid, and paying has refused tax that is not ok
-- since before v0.9.1, the oldest release that upgrades.
ALTER TABLE invoices VALIDATE CONSTRAINT invoices_topup_tax_ok;

-- +goose Down
-- Nothing to undo: validating changes no row.
SELECT 1;
