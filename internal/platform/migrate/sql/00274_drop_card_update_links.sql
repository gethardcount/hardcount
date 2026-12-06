-- +goose Up
-- The card-update link is gone: the page, its tokens and the email that
-- carried it. A customer with no card is emailed the invoice instead,
-- stamped in invoice_emailed_at, so no_pm_notified_at has no reader.
SET LOCAL app.bypass_rls = 'on';

-- A queued card-update email has no sender now and would retry on every
-- dispatch. It ends failed, without its dead link; its activity line stays.
UPDATE email_outbox
SET status = 'failed',
    last_error = 'Not sent: the card-update link email was removed in this release.',
    payload = payload - 'update_url'
WHERE email_type = 'payment_setup_request' AND status = 'pending';

-- An invoice whose card-update email went out takes its time as the
-- invoice email's send-once marker, so the first visit after the upgrade does
-- not email that customer again.
UPDATE invoices SET invoice_emailed_at = no_pm_notified_at
WHERE no_pm_notified_at IS NOT NULL AND invoice_emailed_at IS NULL;

DROP TABLE payment_update_tokens;
ALTER TABLE invoices DROP COLUMN no_pm_notified_at;

-- +goose Down
-- The table comes back empty and the column unset; failed emails stay failed.
ALTER TABLE invoices ADD COLUMN no_pm_notified_at timestamp with time zone;
CREATE TABLE public.payment_update_tokens (
    id text NOT NULL,
    tenant_id text NOT NULL,
    customer_id text NOT NULL,
    invoice_id text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL
);
ALTER TABLE ONLY public.payment_update_tokens FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_pkey PRIMARY KEY (id);
CREATE INDEX idx_payment_tokens_expires ON public.payment_update_tokens USING btree (expires_at);
CREATE INDEX idx_payment_tokens_hash ON public.payment_update_tokens USING btree (token_hash) WHERE (used_at IS NULL);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.payment_update_tokens FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.payment_update_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.payment_update_tokens USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT ALL ON TABLE public.payment_update_tokens TO hardcount_app;
