-- +goose Up
-- Nothing reads or writes these: the customer portal was removed (ADR-051), and
-- an account's Stripe connection is in stripe_provider_credentials.
DROP TABLE billing_provider_connections;
DROP TABLE customer_portal_magic_links;
DROP TABLE customer_portal_sessions;

-- +goose Down
CREATE TABLE public.billing_provider_connections (
    id text DEFAULT ('hc_bpc_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    provider_type text DEFAULT 'stripe'::text NOT NULL,
    environment text DEFAULT 'production'::text NOT NULL,
    display_name text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    secret_ref text,
    last_synced_at timestamp with time zone,
    last_sync_error text,
    connected_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    CONSTRAINT billing_provider_connections_provider_type_check CHECK ((provider_type = 'stripe'::text)),
    CONSTRAINT billing_provider_connections_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'connected'::text, 'sync_error'::text, 'disabled'::text])))
);
ALTER TABLE ONLY public.billing_provider_connections FORCE ROW LEVEL SECURITY;
CREATE TABLE public.customer_portal_magic_links (
    id text DEFAULT ('hc_cpml_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    customer_id text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);
ALTER TABLE ONLY public.customer_portal_magic_links FORCE ROW LEVEL SECURITY;
CREATE TABLE public.customer_portal_sessions (
    id text DEFAULT ('hc_cps_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    customer_id text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);
ALTER TABLE ONLY public.customer_portal_sessions FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.billing_provider_connections
    ADD CONSTRAINT billing_provider_connections_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_token_hash_key UNIQUE (token_hash);
ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_token_hash_key UNIQUE (token_hash);
CREATE INDEX idx_customer_portal_magic_links_customer ON public.customer_portal_magic_links USING btree (tenant_id, livemode, customer_id, created_at DESC) WHERE (used_at IS NULL);
CREATE INDEX idx_customer_portal_magic_links_expires ON public.customer_portal_magic_links USING btree (expires_at) WHERE (used_at IS NULL);
CREATE INDEX idx_customer_portal_sessions_customer ON public.customer_portal_sessions USING btree (tenant_id, livemode, customer_id, created_at DESC);
CREATE INDEX idx_customer_portal_sessions_expires ON public.customer_portal_sessions USING btree (expires_at) WHERE (revoked_at IS NULL);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.billing_provider_connections FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_portal_magic_links FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_portal_sessions FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.billing_provider_connections
    ADD CONSTRAINT billing_provider_connections_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.billing_provider_connections ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.customer_portal_magic_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.customer_portal_sessions ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.billing_provider_connections USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE POLICY tenant_isolation ON public.customer_portal_magic_links USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE POLICY tenant_isolation ON public.customer_portal_sessions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT ALL ON TABLE public.billing_provider_connections TO hardcount_app;
GRANT ALL ON TABLE public.customer_portal_magic_links TO hardcount_app;
GRANT ALL ON TABLE public.customer_portal_sessions TO hardcount_app;
