-- +goose Up
-- Automatic payment retries (dunning) are gone: the policy, the runs and
-- their events, the reminder emails, the dunning.* webhook events and the
-- job that ran them. A declined invoice now waits for Collect payment, a
-- recorded payment or a void. The charge attempts the retries made, and the
-- reminders already sent, stay in each invoice's history. Each table here
-- forces row-level security, so the bypass is turned on to reach every
-- account's rows.
SET LOCAL app.bypass_rls = 'on';

-- A queued reminder has no sender now and would retry on every dispatch. It
-- ends failed; its activity line stays.
UPDATE email_outbox
SET status = 'failed',
    last_error = 'Not sent: automatic payment retries and their reminder emails were removed in this release.'
WHERE email_type IN ('dunning_warning', 'dunning_escalation') AND status = 'pending';

-- The three dunning events are no longer sent: each endpoint's list loses
-- them, and dunning.*, which matched only them, so a later edit of the
-- endpoint is not refused for naming one. An endpoint left with no event is
-- switched off.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('dunning.started', 'dunning.escalated', 'dunning.resolved', 'dunning.*')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('dunning.started', 'dunning.escalated', 'dunning.resolved', 'dunning.*')),
       updated_at = now()
 WHERE events ?| ARRAY['dunning.started', 'dunning.escalated', 'dunning.resolved', 'dunning.*'];

-- The job's lease goes, with its role in the CHECK.
DELETE FROM leader_leases WHERE role = 'dunning';
ALTER TABLE leader_leases DROP CONSTRAINT leader_leases_role_check;
-- hardcount:blocking-ddl-ok: leader_leases has one row per job, four in all
ALTER TABLE leader_leases ADD CONSTRAINT leader_leases_role_check CHECK (role = ANY (ARRAY['billing'::text, 'webhook_outbox'::text, 'email_outbox'::text, 'webhook_delivery'::text]));

-- Each table takes its indexes, triggers, policy and grants with it. The
-- events reference the runs, so they go first.
DROP TABLE invoice_dunning_events;
DROP TABLE invoice_dunning_runs;
DROP TABLE dunning_policies;

-- +goose Down
-- The tables come back empty, so no account has a policy and nothing is
-- retried until one is saved. Failed reminders stay failed and the stripped
-- event names are not put back.
ALTER TABLE leader_leases DROP CONSTRAINT leader_leases_role_check;
-- hardcount:blocking-ddl-ok: leader_leases has one row per job, and Down runs only while developing
ALTER TABLE leader_leases ADD CONSTRAINT leader_leases_role_check CHECK (role = ANY (ARRAY['billing'::text, 'dunning'::text, 'webhook_outbox'::text, 'email_outbox'::text, 'webhook_delivery'::text]));
INSERT INTO leader_leases (role, holder_token)
VALUES ('dunning', (extract(epoch FROM clock_timestamp()) * 1000)::bigint);

CREATE TABLE public.dunning_policies (
    id text DEFAULT ('hc_dpol_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    final_subscription_action text DEFAULT 'none'::text NOT NULL,
    final_invoice_action text DEFAULT 'none'::text NOT NULL,
    retry_days jsonb NOT NULL,
    CONSTRAINT dunning_policies_final_invoice_action_check CHECK ((final_invoice_action = ANY (ARRAY['none'::text, 'mark_uncollectible'::text]))),
    CONSTRAINT dunning_policies_final_subscription_action_check CHECK ((final_subscription_action = ANY (ARRAY['none'::text, 'cancel'::text]))),
    CONSTRAINT dunning_policies_retry_days_check CHECK (((jsonb_typeof(retry_days) = 'array'::text) AND ((jsonb_array_length(retry_days) >= 1) AND (jsonb_array_length(retry_days) <= 15)) AND ((retry_days)::text ~ '^\[[0-9]+(, [0-9]+)*\]$'::text) AND (NOT jsonb_path_exists(retry_days, '$[*]?(@ < 1 || @ > 30)'::jsonpath))))
);
ALTER TABLE ONLY public.dunning_policies FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.dunning_policies
    ADD CONSTRAINT dunning_policies_pkey PRIMARY KEY (id);
-- hardcount:blocking-ddl-ok: the table was just created and is empty
CREATE UNIQUE INDEX idx_dunning_policies_one_per_mode ON public.dunning_policies USING btree (tenant_id, livemode);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.dunning_policies FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.dunning_policies
    ADD CONSTRAINT dunning_policies_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.dunning_policies ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.dunning_policies USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT ALL ON TABLE public.dunning_policies TO hardcount_app;

CREATE TABLE public.invoice_dunning_runs (
    id text DEFAULT ('hc_drun_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    invoice_id text NOT NULL,
    customer_id text,
    state text NOT NULL,
    reason text,
    attempt_count integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone,
    next_action_at timestamp with time zone,
    paused boolean DEFAULT false NOT NULL,
    resolved_at timestamp with time zone,
    resolution text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    awaiting_payment_intent_id text,
    CONSTRAINT invoice_dunning_runs_resolution_check CHECK (((resolution IS NULL) OR (resolution = ANY (ARRAY['payment_recovered'::text, 'invoice_voided'::text, 'invoice_not_collectible'::text, 'retries_exhausted'::text, 'action_failed'::text, 'amount_below_minimum'::text])))),
    CONSTRAINT invoice_dunning_runs_state_check CHECK ((state = ANY (ARRAY['active'::text, 'escalated'::text, 'resolved'::text])))
);
ALTER TABLE ONLY public.invoice_dunning_runs FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_pkey PRIMARY KEY (id);
-- hardcount:blocking-ddl-ok: the table was just created and is empty
CREATE INDEX idx_dunning_runs_due ON public.invoice_dunning_runs USING btree (tenant_id, state, next_action_at) WHERE (state = ANY (ARRAY['active'::text, 'escalated'::text]));
-- hardcount:blocking-ddl-ok: the table was just created and is empty
CREATE INDEX idx_dunning_runs_invoice ON public.invoice_dunning_runs USING btree (tenant_id, invoice_id);
-- hardcount:blocking-ddl-ok: the table was just created and is empty
CREATE UNIQUE INDEX idx_dunning_runs_one_per_invoice ON public.invoice_dunning_runs USING btree (tenant_id, invoice_id);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_dunning_runs FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.invoice_dunning_runs ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.invoice_dunning_runs USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT ALL ON TABLE public.invoice_dunning_runs TO hardcount_app;

CREATE TABLE public.invoice_dunning_events (
    id text DEFAULT ('hc_devt_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    run_id text NOT NULL,
    tenant_id text NOT NULL,
    invoice_id text NOT NULL,
    event_type text NOT NULL,
    state text NOT NULL,
    reason text,
    attempt_count integer DEFAULT 0 NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    recorded_at timestamp with time zone,
    CONSTRAINT invoice_dunning_events_event_type_check CHECK ((event_type = ANY (ARRAY['dunning_started'::text, 'retry_attempted'::text, 'escalated'::text, 'resolved'::text]))),
    CONSTRAINT invoice_dunning_events_state_check CHECK ((state = ANY (ARRAY['active'::text, 'escalated'::text, 'resolved'::text])))
);
ALTER TABLE ONLY public.invoice_dunning_events FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_pkey PRIMARY KEY (id);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_dunning_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.invoice_dunning_runs(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.invoice_dunning_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.invoice_dunning_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT ALL ON TABLE public.invoice_dunning_events TO hardcount_app;
