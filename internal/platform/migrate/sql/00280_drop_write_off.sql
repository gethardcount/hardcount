-- +goose Up
-- Writing off an invoice is gone: nothing moves an invoice to uncollectible
-- now, and invoice.marked_uncollectible is no longer sent. Invoices written
-- off before keep their status and uncollectible_at, and can still be voided
-- or paid. Each endpoint's list loses the event, so a later edit of the
-- endpoint is not refused for naming it; invoice.* and * match other events
-- and stay. An endpoint left with no event is switched off.
-- webhook_endpoints forces row-level security, so the bypass is turned on to
-- reach every account's rows.
SET LOCAL app.bypass_rls = 'on';
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' <> 'invoice.marked_uncollectible'), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' <> 'invoice.marked_uncollectible'),
       updated_at = now()
 WHERE events ? 'invoice.marked_uncollectible';

-- +goose Down
-- Nothing to undo: the stripped event name is not put back, and the earlier
-- release reads an endpoint without it.
SELECT 1;
