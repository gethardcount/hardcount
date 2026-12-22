-- +goose Up
-- A refund made in Stripe is no longer compared with what the card has left,
-- only with what the invoice's credit notes and refunds leave to return, which
-- is never more on an invoice a card paid in full. So the review reason
-- exceeds_card_refundable is gone, and a row that holds it, a dismissed one
-- too, becomes exceeds_creditable.
--
-- The CHECK still allows the old word: a server of the release before may
-- write it while it still runs. Such a row shows the notice of a reason
-- Hardcount does not know, and can be dismissed.
--
-- The table forces row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';
UPDATE invoice_stripe_refunds SET review_reason = 'exceeds_creditable'
 WHERE review_reason = 'exceeds_card_refundable';

-- +goose Down
-- Nothing to undo: which rows held the old reason cannot be told any more, and
-- the release before reads exceeds_creditable too.
SELECT 1;
