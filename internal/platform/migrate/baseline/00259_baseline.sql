-- The starting schema: migration 259. It is the schema of release v0.11.0.
-- goose migration 259 (internal/platform/migrate/baseline.go) runs this
-- file on an empty database, in one transaction (ADR-125).
--
-- Schema changes go in new files in internal/platform/migrate/sql/, from
-- 00260: a database that ran this file never runs it again.

--
-- PostgreSQL database dump
--



SET LOCAL statement_timeout = 0;
SET LOCAL lock_timeout = 0;
SET LOCAL idle_in_transaction_session_timeout = 0;
SET LOCAL standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', true);
SET LOCAL check_function_bodies = false;
SET LOCAL xmloption = content;
SET LOCAL client_min_messages = warning;
SET LOCAL row_security = off;

--
-- Name: btree_gist; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS btree_gist WITH SCHEMA public;


--
-- Name: EXTENSION btree_gist; Type: COMMENT; Schema: -; Owner: -
--



--
-- Name: citext; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS citext WITH SCHEMA public;


--
-- Name: EXTENSION citext; Type: COMMENT; Schema: -; Owner: -
--



--
-- Name: pgcrypto; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA public;


--
-- Name: EXTENSION pgcrypto; Type: COMMENT; Schema: -; Owner: -
--



--
-- Name: audit_log_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.audit_log_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION
        'audit_log is append-only; % is not permitted', TG_OP
        USING HINT = 'To purge rows for retention, drop the trigger temporarily at the DB-admin level.';
END;
$$;


--
-- Name: keep_subscription_item_rows(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.keep_subscription_item_rows() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.deleted_at IS NULL AND OLD.deleted_at IS NOT NULL THEN
            RAISE EXCEPTION 'un-deleting subscription_items is not supported: no flow maintains billing_intervals for resurrection (ADR-101)';
        END IF;
        RETURN NEW;
    END IF;
    -- A delete that cascades from the subscription's own delete passes: the
    -- subscription's billing_intervals rows go with it.
    IF NOT EXISTS (SELECT 1 FROM subscriptions WHERE id = OLD.subscription_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'hard-deleting subscription_items is not supported: no flow maintains billing_intervals for a vanished row (ADR-101)';
END;
$$;


--
-- Name: leader_fence(text, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.leader_fence(p_role text, p_token bigint) RETURNS boolean
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$
    SELECT EXISTS (
        SELECT 1 FROM leader_leases
         WHERE role = p_role AND holder_token = p_token AND expires_at > now())
$$;


--
-- Name: leader_pause(text, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.leader_pause(p_role text, p_by text, p_reason text) RETURNS boolean
    LANGUAGE sql
    AS $$
    UPDATE leader_leases
       SET paused_at = now(), paused_by = p_by, pause_reason = p_reason,
           holder_id = NULL, acquired_at = NULL, heartbeat_at = NULL, expires_at = NULL
     WHERE role = p_role AND paused_at IS NULL
    RETURNING true
$$;


--
-- Name: leader_unpause(text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.leader_unpause(p_role text) RETURNS boolean
    LANGUAGE sql
    AS $$
    UPDATE leader_leases
       SET paused_at = NULL, paused_by = NULL, pause_reason = NULL
     WHERE role = p_role AND paused_at IS NOT NULL
    RETURNING true
$$;


--
-- Name: plan_price_match_ok(jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.plan_price_match_ok(m jsonb) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT CASE WHEN jsonb_typeof(m) IS DISTINCT FROM 'object' THEN false
        ELSE (SELECT count(*) <= 16
                 AND bool_and(jsonb_typeof(e.value) = 'string'
                     AND length(e.key) BETWEEN 1 AND 100
                     AND length(e.value #>> '{}') BETWEEN 1 AND 100) IS NOT FALSE
                FROM jsonb_each(m) AS e)
    END
$$;


--
-- Name: set_livemode_from_session(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.set_livemode_from_session() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    mode text := current_setting('app.livemode', true);
BEGIN
    IF mode = 'on' THEN
        NEW.livemode := true;
    ELSIF mode = 'off' THEN
        NEW.livemode := false;
    ELSE
        RAISE EXCEPTION 'insert into % needs app.livemode set to on or off, got %',
            TG_TABLE_NAME, coalesce(quote_literal(mode), 'no value')
            USING HINT = 'Run the insert in a transaction that calls set_config(''app.livemode'', ''on'' or ''off'', true).';
    END IF;
    RETURN NEW;
END;
$$;


SET LOCAL default_table_access_method = heap;

--
-- Name: api_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.api_keys (
    id text DEFAULT ('hc_key_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    key_prefix text NOT NULL,
    key_hash text NOT NULL,
    key_type text NOT NULL,
    name text NOT NULL,
    tenant_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    key_salt text DEFAULT ''::text NOT NULL,
    livemode boolean NOT NULL,
    CONSTRAINT api_keys_hash_shape_check CHECK ((key_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT api_keys_key_type_check CHECK ((key_type = ANY (ARRAY['secret'::text, 'ingest'::text]))),
    CONSTRAINT api_keys_name_check CHECK ((btrim(name) <> ''::text)),
    CONSTRAINT api_keys_prefix_shape_check CHECK (((key_prefix ~ '^hc_(secret|ingest)_(live|test)_[0-9a-f]{12}$'::text) AND (split_part(key_prefix, '_'::text, 2) = key_type) AND ((split_part(key_prefix, '_'::text, 3) = 'live'::text) = livemode))),
    CONSTRAINT api_keys_salt_shape_check CHECK ((key_salt ~ '^([0-9a-f]{32})?$'::text))
);

ALTER TABLE ONLY public.api_keys FORCE ROW LEVEL SECURITY;


--
-- Name: audit_log; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.audit_log (
    id text DEFAULT ('hc_aud_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    actor_type text NOT NULL,
    actor_id text NOT NULL,
    action text NOT NULL,
    resource_type text NOT NULL,
    resource_id text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    ip_address text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    resource_label text DEFAULT ''::text,
    livemode boolean DEFAULT true NOT NULL,
    request_id text,
    CONSTRAINT audit_log_actor_type_check CHECK ((actor_type = ANY (ARRAY['api_key'::text, 'user'::text, 'system'::text, 'customer'::text])))
);

ALTER TABLE ONLY public.audit_log FORCE ROW LEVEL SECURITY;


--
-- Name: billing_intervals; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.billing_intervals (
    id text DEFAULT ('hc_biv_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    subscription_id text NOT NULL,
    subscription_item_id text NOT NULL,
    plan_id text NOT NULL,
    starts_at timestamp with time zone NOT NULL,
    ends_at timestamp with time zone,
    source text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_intervals_range_check CHECK (((ends_at IS NULL) OR (ends_at >= starts_at)))
);

ALTER TABLE ONLY public.billing_intervals FORCE ROW LEVEL SECURITY;


--
-- Name: billing_provider_connections; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: checkout_sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.checkout_sessions (
    id text NOT NULL,
    tenant_id text NOT NULL,
    invoice_id text NOT NULL,
    livemode boolean NOT NULL,
    stripe_session_id text,
    url text,
    amount_cents bigint NOT NULL,
    currency text NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    expires_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT checkout_sessions_status_check CHECK ((status = ANY (ARRAY['open'::text, 'superseded'::text, 'completed'::text, 'invoice_settled'::text, 'expired'::text])))
);

ALTER TABLE ONLY public.checkout_sessions FORCE ROW LEVEL SECURITY;


--
-- Name: credit_note_line_items; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.credit_note_line_items (
    id text DEFAULT ('hc_cnli_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    credit_note_id text NOT NULL,
    tenant_id text NOT NULL,
    invoice_line_item_id text,
    description text NOT NULL,
    quantity bigint DEFAULT 0 NOT NULL,
    unit_amount_cents bigint DEFAULT 0 NOT NULL,
    amount_cents bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL
);

ALTER TABLE ONLY public.credit_note_line_items FORCE ROW LEVEL SECURITY;


--
-- Name: credit_notes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.credit_notes (
    id text DEFAULT ('hc_cn_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    invoice_id text NOT NULL,
    customer_id text NOT NULL,
    credit_note_number text NOT NULL,
    status text DEFAULT 'draft'::text NOT NULL,
    reason text NOT NULL,
    subtotal_cents bigint DEFAULT 0 NOT NULL,
    tax_amount_cents bigint DEFAULT 0 NOT NULL,
    total_cents bigint DEFAULT 0 NOT NULL,
    refund_amount_cents bigint DEFAULT 0 NOT NULL,
    credit_amount_cents bigint DEFAULT 0 NOT NULL,
    currency text DEFAULT 'USD'::text NOT NULL,
    issued_at timestamp with time zone,
    voided_at timestamp with time zone,
    refund_status text DEFAULT 'none'::text,
    stripe_refund_id text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    tax_transaction_id text,
    out_of_band_amount_cents bigint DEFAULT 0 NOT NULL,
    tax_reversal_pending boolean DEFAULT false NOT NULL,
    commit_retired_cents bigint DEFAULT 0 NOT NULL,
    recorded_at timestamp with time zone,
    bill_to_snapshot jsonb,
    supplier_snapshot jsonb,
    refund_unknown_key text,
    recorded_from_stripe boolean DEFAULT false NOT NULL,
    returned_another_way_at timestamp with time zone,
    CONSTRAINT credit_notes_out_of_band_amount_cents_check CHECK ((out_of_band_amount_cents >= 0)),
    CONSTRAINT credit_notes_refund_status_check CHECK ((refund_status = ANY (ARRAY['none'::text, 'pending'::text, 'succeeded'::text, 'failed'::text, 'unknown'::text]))),
    CONSTRAINT credit_notes_status_check CHECK ((status = ANY (ARRAY['draft'::text, 'issued'::text, 'voided'::text])))
);

ALTER TABLE ONLY public.credit_notes FORCE ROW LEVEL SECURITY;


--
-- Name: COLUMN credit_notes.bill_to_snapshot; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.credit_notes.bill_to_snapshot IS 'Buyer details the credit note was issued with (domain.DocumentBillTo). Written at issue; NULL on drafts and on credit notes issued before migration 0177, which render live.';


--
-- Name: COLUMN credit_notes.supplier_snapshot; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.credit_notes.supplier_snapshot IS 'Seller details the credit note was issued with (domain.DocumentSupplier). Written at issue; NULL on drafts and on credit notes issued before migration 0177, which render live.';


--
-- Name: customer_billing_profiles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.customer_billing_profiles (
    customer_id text NOT NULL,
    tenant_id text NOT NULL,
    legal_name text,
    phone text,
    address_line1 text,
    address_line2 text,
    city text,
    state text,
    postal_code text,
    country text,
    currency text DEFAULT 'USD'::text,
    profile_status text DEFAULT 'missing'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    tax_id text DEFAULT ''::text NOT NULL,
    tax_id_type text DEFAULT ''::text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    tax_status text DEFAULT 'standard'::text NOT NULL,
    tax_exempt_reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT customer_billing_profiles_profile_status_check CHECK ((profile_status = ANY (ARRAY['missing'::text, 'incomplete'::text, 'ready'::text]))),
    CONSTRAINT customer_billing_profiles_tax_status_check CHECK ((tax_status = ANY (ARRAY['standard'::text, 'exempt'::text, 'reverse_charge'::text])))
);

ALTER TABLE ONLY public.customer_billing_profiles FORCE ROW LEVEL SECURITY;


--
-- Name: customer_credit_ledger; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.customer_credit_ledger (
    id text DEFAULT ('hc_ccl_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    customer_id text NOT NULL,
    entry_type text NOT NULL,
    amount_cents bigint NOT NULL,
    balance_after bigint NOT NULL,
    description text NOT NULL,
    invoice_id text,
    expires_at timestamp with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    consumed_cents bigint DEFAULT 0 NOT NULL,
    source_credit_note_id text,
    source_invoice_reversal_id text,
    grant_kind text,
    source_invoice_id text,
    cn_retired_cents bigint DEFAULT 0 NOT NULL,
    currency text NOT NULL,
    CONSTRAINT credit_ledger_grant_kind_check CHECK ((grant_kind = ANY (ARRAY['commit'::text, 'promotional'::text]))),
    CONSTRAINT customer_credit_ledger_consumed_cents_check CHECK (((consumed_cents >= 0) AND ((entry_type <> 'grant'::text) OR (consumed_cents <= amount_cents)))),
    CONSTRAINT customer_credit_ledger_currency_check CHECK (((currency IS NOT NULL) AND (currency ~ '^[A-Z]{3}$'::text))),
    CONSTRAINT customer_credit_ledger_entry_type_check CHECK ((entry_type = ANY (ARRAY['grant'::text, 'usage'::text, 'expiry'::text, 'adjustment'::text])))
);

ALTER TABLE ONLY public.customer_credit_ledger FORCE ROW LEVEL SECURITY;


--
-- Name: customer_portal_magic_links; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: customer_portal_sessions; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: customer_price_overrides; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.customer_price_overrides (
    id text DEFAULT ('hc_cpo_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    customer_id text NOT NULL,
    price_id text NOT NULL,
    mode text NOT NULL,
    unit_amount_cents numeric DEFAULT 0 NOT NULL,
    tiers jsonb DEFAULT '[]'::jsonb NOT NULL,
    package_size bigint DEFAULT 0 NOT NULL,
    package_amount_cents numeric DEFAULT 0 NOT NULL,
    reason text,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    deactivated_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT customer_price_overrides_mode_check CHECK ((mode = ANY (ARRAY['per_unit'::text, 'graduated'::text, 'package'::text])))
);

ALTER TABLE ONLY public.customer_price_overrides FORCE ROW LEVEL SECURITY;


--
-- Name: customers; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.customers (
    id text DEFAULT ('hc_cus_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    external_id text NOT NULL,
    display_name text NOT NULL,
    email text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    email_bidx text,
    email_status text DEFAULT 'unknown'::text NOT NULL,
    email_last_bounced_at timestamp with time zone,
    email_bounce_reason text,
    stripe_customer_id text,
    additional_emails text DEFAULT ''::text NOT NULL,
    cost_dashboard_token_hash text,
    CONSTRAINT customers_email_status_check CHECK ((email_status = ANY (ARRAY['unknown'::text, 'ok'::text, 'bounced'::text, 'complained'::text]))),
    CONSTRAINT customers_status_check CHECK ((status = ANY (ARRAY['active'::text, 'archived'::text])))
);

ALTER TABLE ONLY public.customers FORCE ROW LEVEL SECURITY;


--
-- Name: COLUMN customers.email_bidx; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.customers.email_bidx IS 'HMAC-SHA256(HARDCOUNT_EMAIL_BIDX_KEY, lower(email)). Blind index used for magic-link email lookup; encrypted-at-rest email is not directly queryable.';


--
-- Name: dashboard_sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dashboard_sessions (
    id_hash text NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    user_agent text,
    ip text,
    user_id text NOT NULL
);

ALTER TABLE ONLY public.dashboard_sessions FORCE ROW LEVEL SECURITY;


--
-- Name: dunning_policies; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: email_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.email_outbox (
    id text DEFAULT ('hc_emob_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    email_type text NOT NULL,
    payload jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    dispatched_at timestamp with time zone,
    livemode boolean DEFAULT true NOT NULL,
    delivery_state text DEFAULT 'unknown'::text NOT NULL,
    skip_reason text,
    actor_type text,
    actor_id text,
    effective_at timestamp with time zone NOT NULL,
    CONSTRAINT email_outbox_actor_pair_check CHECK (((actor_type IS NULL) = (actor_id IS NULL))),
    CONSTRAINT email_outbox_actor_type_check CHECK ((actor_type = ANY (ARRAY['user'::text, 'api_key'::text, 'customer'::text, 'system'::text]))),
    CONSTRAINT email_outbox_delivery_state_check CHECK ((delivery_state = ANY (ARRAY['unknown'::text, 'delivered'::text, 'bounced'::text, 'complained'::text]))),
    CONSTRAINT email_outbox_skip_reason_check CHECK ((skip_reason = ANY (ARRAY['paid'::text, 'voided'::text, 'uncollectible'::text, 'gone'::text]))),
    CONSTRAINT email_outbox_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'dispatched'::text, 'failed'::text, 'skipped'::text])))
);

ALTER TABLE ONLY public.email_outbox FORCE ROW LEVEL SECURITY;


--
-- Name: idempotency_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.idempotency_keys (
    tenant_id text NOT NULL,
    key text NOT NULL,
    http_method text NOT NULL,
    http_path text NOT NULL,
    status_code integer NOT NULL,
    response_body bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone DEFAULT (now() + '24:00:00'::interval) NOT NULL,
    request_fingerprint bytea,
    livemode boolean DEFAULT true NOT NULL
);

ALTER TABLE ONLY public.idempotency_keys FORCE ROW LEVEL SECURITY;


--
-- Name: invoice_charge_attempts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invoice_charge_attempts (
    id text DEFAULT ('hc_ica_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    invoice_id text NOT NULL,
    stripe_payment_intent_id text DEFAULT ''::text NOT NULL,
    trigger_source text NOT NULL,
    outcome text NOT NULL,
    provider_reason text DEFAULT ''::text NOT NULL,
    amount_cents bigint DEFAULT 0 NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    decline_code text DEFAULT ''::text NOT NULL,
    stripe_payment_method_id text DEFAULT ''::text NOT NULL,
    actor_type text,
    actor_id text,
    effective_at timestamp with time zone NOT NULL,
    CONSTRAINT invoice_charge_attempts_actor_pair_check CHECK (((actor_type IS NULL) = (actor_id IS NULL))),
    CONSTRAINT invoice_charge_attempts_actor_type_check CHECK ((actor_type = ANY (ARRAY['user'::text, 'api_key'::text, 'customer'::text, 'system'::text]))),
    CONSTRAINT invoice_charge_attempts_outcome_check CHECK ((outcome = ANY (ARRAY['pending'::text, 'unknown'::text, 'failed'::text, 'succeeded'::text, 'below_minimum'::text]))),
    CONSTRAINT invoice_charge_attempts_stripe_payment_intent_id_check CHECK ((NOT starts_with(stripe_payment_intent_id, 'out_of_band:'::text))),
    CONSTRAINT invoice_charge_attempts_trigger_source_check CHECK ((trigger_source = ANY (ARRAY['auto_charge'::text, 'charge_now'::text, 'dunning_retry'::text, 'external'::text])))
);

ALTER TABLE ONLY public.invoice_charge_attempts FORCE ROW LEVEL SECURITY;


--
-- Name: invoice_disputes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invoice_disputes (
    id text DEFAULT ('hc_dsp_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    invoice_id text NOT NULL,
    stripe_dispute_id text NOT NULL,
    stripe_charge_id text DEFAULT ''::text NOT NULL,
    stripe_payment_intent_id text NOT NULL,
    status text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    amount_cents bigint NOT NULL,
    currency text NOT NULL,
    evidence_due_by timestamp with time zone,
    opened_at timestamp with time zone NOT NULL,
    closed_at timestamp with time zone,
    last_event_at timestamp with time zone NOT NULL,
    last_stripe_event_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    credit_note_id text,
    CONSTRAINT invoice_disputes_amount_cents_check CHECK ((amount_cents >= 0)),
    CONSTRAINT invoice_disputes_closed_at_matches_status CHECK (((closed_at IS NOT NULL) = (status = ANY (ARRAY['warning_closed'::text, 'won'::text, 'lost'::text, 'prevented'::text])))),
    CONSTRAINT invoice_disputes_currency_check CHECK (((currency <> ''::text) AND (currency = upper(currency)))),
    CONSTRAINT invoice_disputes_status_check CHECK ((status = ANY (ARRAY['warning_needs_response'::text, 'warning_under_review'::text, 'warning_closed'::text, 'needs_response'::text, 'under_review'::text, 'appeal_needs_response'::text, 'appeal_under_review'::text, 'won'::text, 'lost'::text, 'prevented'::text]))),
    CONSTRAINT invoice_disputes_stripe_dispute_id_check CHECK ((stripe_dispute_id <> ''::text)),
    CONSTRAINT invoice_disputes_stripe_payment_intent_id_check CHECK ((stripe_payment_intent_id <> ''::text))
);

ALTER TABLE ONLY public.invoice_disputes FORCE ROW LEVEL SECURITY;


--
-- Name: invoice_dunning_events; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: invoice_dunning_runs; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: invoice_line_items; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invoice_line_items (
    id text DEFAULT ('hc_ili_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    invoice_id text NOT NULL,
    tenant_id text NOT NULL,
    line_type text NOT NULL,
    meter_id text,
    description text NOT NULL,
    quantity bigint DEFAULT 0 NOT NULL,
    unit_amount_cents bigint DEFAULT 0 NOT NULL,
    amount_cents bigint DEFAULT 0 NOT NULL,
    tax_amount_cents bigint DEFAULT 0 NOT NULL,
    total_amount_cents bigint DEFAULT 0 NOT NULL,
    currency text DEFAULT 'USD'::text NOT NULL,
    pricing_mode text,
    billing_period_start timestamp with time zone,
    billing_period_end timestamp with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    proration_factor numeric(10,6),
    livemode boolean DEFAULT true NOT NULL,
    tax_jurisdiction text DEFAULT ''::text NOT NULL,
    tax_code text DEFAULT ''::text NOT NULL,
    tax_reason text DEFAULT ''::text NOT NULL,
    tax_rate numeric(7,4) DEFAULT 0 NOT NULL,
    quantity_decimal numeric(38,12) DEFAULT 0 NOT NULL,
    commit_granted_cents bigint,
    nominal_unit_amount_decimal numeric,
    meter_unit text,
    price_id text,
    dimension_match jsonb,
    credit_valid_days integer,
    CONSTRAINT invoice_line_items_commit_check CHECK (((commit_granted_cents IS NULL) OR ((line_type = 'add_on'::text) AND (commit_granted_cents > 0)))),
    CONSTRAINT invoice_line_items_line_type_check CHECK ((line_type = ANY (ARRAY['base_fee'::text, 'usage'::text, 'add_on'::text])))
);

ALTER TABLE ONLY public.invoice_line_items FORCE ROW LEVEL SECURITY;


--
-- Name: invoice_stripe_refunds; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invoice_stripe_refunds (
    id text DEFAULT ('hc_srf_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    invoice_id text NOT NULL,
    stripe_refund_id text NOT NULL,
    stripe_payment_intent_id text NOT NULL,
    stripe_charge_id text DEFAULT ''::text NOT NULL,
    amount_cents bigint NOT NULL,
    currency text NOT NULL,
    status text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    failure_reason text DEFAULT ''::text NOT NULL,
    outcome text NOT NULL,
    review_reason text DEFAULT ''::text NOT NULL,
    credit_note_id text,
    dismissed_note text DEFAULT ''::text NOT NULL,
    dismissed_at timestamp with time zone,
    refund_created_at timestamp with time zone NOT NULL,
    first_event_at timestamp with time zone NOT NULL,
    last_event_at timestamp with time zone NOT NULL,
    last_stripe_event_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT invoice_stripe_refunds_amount_cents_check CHECK ((amount_cents > 0)),
    CONSTRAINT invoice_stripe_refunds_credit_note_matches_outcome CHECK (((credit_note_id IS NOT NULL) = (outcome = 'credit_note'::text))),
    CONSTRAINT invoice_stripe_refunds_currency_check CHECK (((currency <> ''::text) AND (currency = upper(currency)))),
    CONSTRAINT invoice_stripe_refunds_dismissed_at_matches_outcome CHECK (((dismissed_at IS NOT NULL) = (outcome = 'dismissed'::text))),
    CONSTRAINT invoice_stripe_refunds_outcome_check CHECK ((outcome = ANY (ARRAY['awaiting'::text, 'credit_note'::text, 'other_payment'::text, 'needs_review'::text, 'not_refunded'::text, 'dismissed'::text]))),
    CONSTRAINT invoice_stripe_refunds_review_reason_check CHECK ((review_reason = ANY (ARRAY[''::text, 'invoice_not_paid'::text, 'currency_mismatch'::text, 'seen_late'::text, 'credit_note_refund_failed'::text, 'exceeds_card_refundable'::text, 'exceeds_creditable'::text, 'credit_note_not_written'::text]))),
    CONSTRAINT invoice_stripe_refunds_review_reason_matches_outcome CHECK ((((review_reason <> ''::text) = (outcome = ANY (ARRAY['needs_review'::text, 'dismissed'::text]))) OR (outcome = 'credit_note'::text))),
    CONSTRAINT invoice_stripe_refunds_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'requires_action'::text, 'succeeded'::text, 'failed'::text, 'canceled'::text]))),
    CONSTRAINT invoice_stripe_refunds_stripe_payment_intent_id_check CHECK ((stripe_payment_intent_id <> ''::text)),
    CONSTRAINT invoice_stripe_refunds_stripe_refund_id_check CHECK ((stripe_refund_id <> ''::text))
);

ALTER TABLE ONLY public.invoice_stripe_refunds FORCE ROW LEVEL SECURITY;


--
-- Name: invoices; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invoices (
    id text DEFAULT ('hc_inv_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    customer_id text NOT NULL,
    subscription_id text,
    invoice_number text,
    status text DEFAULT 'draft'::text NOT NULL,
    payment_status text DEFAULT 'pending'::text NOT NULL,
    currency text DEFAULT 'USD'::text NOT NULL,
    subtotal_cents bigint DEFAULT 0 NOT NULL,
    discount_cents bigint DEFAULT 0 NOT NULL,
    tax_amount_cents bigint DEFAULT 0 NOT NULL,
    total_amount_cents bigint DEFAULT 0 NOT NULL,
    amount_due_cents bigint DEFAULT 0 NOT NULL,
    amount_paid_cents bigint DEFAULT 0 NOT NULL,
    billing_period_start timestamp with time zone NOT NULL,
    billing_period_end timestamp with time zone NOT NULL,
    issued_at timestamp with time zone,
    due_at timestamp with time zone,
    paid_at timestamp with time zone,
    voided_at timestamp with time zone,
    stripe_payment_intent_id text,
    last_payment_error text,
    pdf_object_key text,
    net_payment_term_days integer DEFAULT 30 NOT NULL,
    memo text,
    footer text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    credits_applied_cents bigint DEFAULT 0 NOT NULL,
    tax_name text DEFAULT ''::text NOT NULL,
    tax_country text DEFAULT ''::text NOT NULL,
    tax_id text DEFAULT ''::text NOT NULL,
    auto_charge_pending boolean DEFAULT false NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    tax_provider text DEFAULT ''::text NOT NULL,
    tax_calculation_id text DEFAULT ''::text NOT NULL,
    tax_reverse_charge boolean DEFAULT false NOT NULL,
    tax_exempt_reason text DEFAULT ''::text NOT NULL,
    tax_status text DEFAULT 'ok'::text NOT NULL,
    tax_deferred_at timestamp with time zone,
    tax_retry_count integer DEFAULT 0 NOT NULL,
    tax_pending_reason text DEFAULT ''::text NOT NULL,
    tax_transaction_id text,
    billing_reason text,
    tax_error_code text,
    tax_next_retry_at timestamp with time zone,
    payment_card_brand text,
    payment_card_last4 text,
    tax_rate numeric(7,4) DEFAULT 0 NOT NULL,
    public_token_encrypted text,
    public_token_hash text,
    uncollectible_at timestamp with time zone,
    failure_notified_pi text,
    tax_reversed_at timestamp with time zone,
    payment_anomaly_kind text,
    payment_anomaly_payment_intent_id text,
    payment_anomaly_captured_cents bigint,
    billing_timezone text,
    auto_charge_claimed_until timestamp with time zone,
    no_pm_notified_at timestamp with time zone,
    charge_attempt_seq bigint DEFAULT 0 NOT NULL,
    provider_payment_status text,
    provider_synced_at timestamp with time zone,
    bill_to_snapshot jsonb,
    supplier_snapshot jsonb,
    below_minimum_at timestamp with time zone,
    paid_out_of_band boolean DEFAULT false NOT NULL,
    invoice_emailed_at timestamp with time zone,
    tax_inclusive boolean DEFAULT false NOT NULL,
    CONSTRAINT invoices_billing_reason_check CHECK (((billing_reason IS NULL) OR (billing_reason = ANY (ARRAY['subscription_cycle'::text, 'subscription_create'::text, 'subscription_cancel'::text, 'subscription_update'::text, 'manual'::text, 'threshold'::text, 'topup'::text])))),
    CONSTRAINT invoices_invoice_number_check CHECK (((invoice_number IS NOT NULL) OR ((billing_reason = 'topup'::text) AND (status = ANY (ARRAY['draft'::text, 'voided'::text]))))),
    CONSTRAINT invoices_paid_out_of_band_check CHECK (((NOT paid_out_of_band) OR (stripe_payment_intent_id IS NULL))),
    CONSTRAINT invoices_payment_status_check CHECK ((payment_status = ANY (ARRAY['pending'::text, 'processing'::text, 'succeeded'::text, 'failed'::text, 'unknown'::text]))),
    CONSTRAINT invoices_status_check CHECK ((status = ANY (ARRAY['draft'::text, 'finalized'::text, 'paid'::text, 'voided'::text, 'uncollectible'::text]))),
    CONSTRAINT invoices_stripe_payment_intent_id_check CHECK ((NOT starts_with(stripe_payment_intent_id, 'out_of_band:'::text))),
    CONSTRAINT invoices_tax_error_code_check CHECK (((tax_error_code IS NULL) OR (tax_error_code = ANY (ARRAY['customer_data_invalid'::text, 'jurisdiction_unsupported'::text, 'provider_outage'::text, 'provider_auth'::text, 'provider_not_configured'::text, 'unknown'::text])))),
    CONSTRAINT invoices_tax_status_check CHECK ((tax_status = ANY (ARRAY['ok'::text, 'pending'::text])))
);

ALTER TABLE ONLY public.invoices FORCE ROW LEVEL SECURITY;


--
-- Name: COLUMN invoices.charge_attempt_seq; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.invoices.charge_attempt_seq IS 'Seeds the Stripe charge idempotency key (hardcount_inv_<id>_<seq>). Bumped ONLY by writes that record a charge attempt outcome — i.e. every UPDATE that stamps stripe_payment_intent_id. Never bumped by the auto-charge lease, and never by unrelated writers.';


--
-- Name: COLUMN invoices.provider_payment_status; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.invoices.provider_payment_status IS 'Verbatim Stripe PaymentIntent status at the last reconciler poll. An observation, not a money fact — payment_status remains authoritative.';


--
-- Name: COLUMN invoices.provider_synced_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.invoices.provider_synced_at IS 'When the reconciler last observed provider_payment_status. Orders the in-flight sweep so a never-resolving row cannot head the queue forever.';


--
-- Name: COLUMN invoices.bill_to_snapshot; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.invoices.bill_to_snapshot IS 'Buyer details the invoice was issued with (domain.DocumentBillTo). Written when the invoice leaves draft; NULL on drafts and on invoices issued before migration 0177, which render live.';


--
-- Name: COLUMN invoices.supplier_snapshot; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.invoices.supplier_snapshot IS 'Seller details the invoice was issued with (domain.DocumentSupplier). Written when the invoice leaves draft; NULL on drafts and on invoices issued before migration 0177, which render live.';


--
-- Name: leader_leases; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.leader_leases (
    role text NOT NULL,
    holder_token bigint NOT NULL,
    holder_id text,
    acquired_at timestamp with time zone,
    heartbeat_at timestamp with time zone,
    expires_at timestamp with time zone,
    last_tick_ended_at timestamp with time zone,
    last_tick_holder text,
    paused_at timestamp with time zone,
    paused_by text,
    pause_reason text,
    not_before timestamp with time zone,
    CONSTRAINT leader_leases_held_shape CHECK ((((holder_id IS NULL) = (acquired_at IS NULL)) AND ((holder_id IS NULL) = (heartbeat_at IS NULL)) AND ((holder_id IS NULL) = (expires_at IS NULL)))),
    CONSTRAINT leader_leases_holder_id_check CHECK (((holder_id IS NULL) OR ((length(holder_id) >= 1) AND (length(holder_id) <= 200)))),
    CONSTRAINT leader_leases_holder_token_check CHECK ((holder_token > 0)),
    CONSTRAINT leader_leases_lease_after_acquire CHECK (((holder_id IS NULL) OR (expires_at > acquired_at))),
    CONSTRAINT leader_leases_pause_shape CHECK (((paused_at IS NULL) = (paused_by IS NULL))),
    CONSTRAINT leader_leases_paused_is_unheld CHECK (((paused_at IS NULL) OR (holder_id IS NULL))),
    CONSTRAINT leader_leases_role_check CHECK ((role = ANY (ARRAY['billing'::text, 'dunning'::text, 'webhook_outbox'::text, 'email_outbox'::text, 'webhook_delivery'::text])))
);


--
-- Name: COLUMN leader_leases.not_before; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.leader_leases.not_before IS 'Acquire refuses until this instant (set after a lost tick, cleared by a completed one). Cadence only — never a completion.';


--
-- Name: leader_status; Type: VIEW; Schema: public; Owner: -
--

CREATE VIEW public.leader_status AS
 SELECT role,
    holder_id,
    holder_token,
    ((expires_at > now()) IS TRUE) AS held,
    acquired_at,
    heartbeat_at,
    expires_at,
    round(EXTRACT(epoch FROM (expires_at - now())), 1) AS expires_in_s,
    last_tick_holder,
    last_tick_ended_at,
    round(EXTRACT(epoch FROM (now() - last_tick_ended_at)), 1) AS last_tick_age_s,
    paused_at,
    paused_by,
    pause_reason,
    not_before,
    round(EXTRACT(epoch FROM (not_before - now())), 1) AS not_before_in_s
   FROM public.leader_leases;


--
-- Name: login_throttle; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.login_throttle (
    subject text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    blocked_until timestamp with time zone,
    signed_in_at timestamp with time zone,
    CONSTRAINT login_throttle_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT login_throttle_subject_check CHECK ((subject ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: member_invitations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.member_invitations (
    id text NOT NULL,
    tenant_id text NOT NULL,
    email text NOT NULL,
    token_hash text NOT NULL,
    invited_by_user_id text NOT NULL,
    role text DEFAULT 'member'::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    accepted_at timestamp with time zone,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT member_invitations_role_check CHECK ((role = ANY (ARRAY['owner'::text, 'admin'::text, 'member'::text])))
);

ALTER TABLE ONLY public.member_invitations FORCE ROW LEVEL SECURITY;


--
-- Name: meters; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.meters (
    id text DEFAULT ('hc_mtr_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    event_name text NOT NULL,
    name text NOT NULL,
    unit text DEFAULT 'unit'::text NOT NULL,
    aggregation text DEFAULT 'sum'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    CONSTRAINT meters_aggregation_check CHECK ((aggregation = ANY (ARRAY['sum'::text, 'count'::text, 'max'::text, 'last'::text])))
);

ALTER TABLE ONLY public.meters FORCE ROW LEVEL SECURITY;


--
-- Name: password_reset_tokens; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.password_reset_tokens (
    id text DEFAULT ('hc_prt_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    user_id text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: payment_methods; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.payment_methods (
    id text DEFAULT ('hc_pm_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    customer_id text NOT NULL,
    stripe_payment_method_id text NOT NULL,
    type text DEFAULT 'card'::text NOT NULL,
    card_brand text,
    card_last4 text,
    card_exp_month integer,
    card_exp_year integer,
    is_default boolean DEFAULT false NOT NULL,
    detached_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    card_fingerprint text
);

ALTER TABLE ONLY public.payment_methods FORCE ROW LEVEL SECURITY;


--
-- Name: payment_update_tokens; Type: TABLE; Schema: public; Owner: -
--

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


--
-- Name: plan_price_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.plan_price_versions (
    id text DEFAULT ('hc_ppv_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    price_id text NOT NULL,
    valid_from timestamp with time zone NOT NULL,
    removed boolean DEFAULT false NOT NULL,
    mode text,
    unit_amount_cents numeric,
    tiers jsonb,
    package_size bigint,
    package_amount_cents numeric,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT plan_price_versions_mode_check CHECK ((mode = ANY (ARRAY['per_unit'::text, 'graduated'::text, 'package'::text]))),
    CONSTRAINT plan_price_versions_package_amount_cents_check CHECK ((package_amount_cents >= (0)::numeric)),
    CONSTRAINT plan_price_versions_package_size_check CHECK ((package_size > 0)),
    CONSTRAINT plan_price_versions_shape CHECK (((removed AND (mode IS NULL) AND (unit_amount_cents IS NULL) AND (tiers IS NULL) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'per_unit'::text) AND (unit_amount_cents IS NOT NULL) AND (tiers IS NULL) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'graduated'::text) AND (unit_amount_cents IS NULL) AND (jsonb_typeof(tiers) = 'array'::text) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'package'::text) AND (unit_amount_cents IS NULL) AND (tiers IS NULL) AND (package_size IS NOT NULL) AND (package_amount_cents IS NOT NULL)))),
    CONSTRAINT plan_price_versions_unit_amount_cents_check CHECK ((unit_amount_cents >= (0)::numeric))
);

ALTER TABLE ONLY public.plan_price_versions FORCE ROW LEVEL SECURITY;


--
-- Name: plan_prices; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.plan_prices (
    id text DEFAULT ('hc_prc_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    plan_id text NOT NULL,
    meter_id text NOT NULL,
    dimension_match jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT plan_prices_dimension_match_check CHECK (public.plan_price_match_ok(dimension_match))
);

ALTER TABLE ONLY public.plan_prices FORCE ROW LEVEL SECURITY;


--
-- Name: plans; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.plans (
    id text DEFAULT ('hc_pln_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    description text,
    currency text DEFAULT 'USD'::text NOT NULL,
    billing_interval text DEFAULT 'monthly'::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    base_amount_cents bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    tax_code text DEFAULT ''::text NOT NULL,
    base_bill_timing text DEFAULT 'in_arrears'::text NOT NULL,
    CONSTRAINT plans_base_bill_timing_check CHECK ((base_bill_timing = ANY (ARRAY['in_advance'::text, 'in_arrears'::text]))),
    CONSTRAINT plans_billing_interval_check CHECK ((billing_interval = ANY (ARRAY['monthly'::text, 'yearly'::text]))),
    CONSTRAINT plans_status_check CHECK ((status = ANY (ARRAY['active'::text, 'archived'::text])))
);

ALTER TABLE ONLY public.plans FORCE ROW LEVEL SECURITY;


--
-- Name: provider_cost_rates; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_cost_rates (
    id text DEFAULT ('hc_pcr_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    token_type text NOT NULL,
    unit_cost_cents numeric(22,12) NOT NULL,
    currency text DEFAULT 'USD'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT provider_cost_rates_unit_cost_cents_check CHECK ((unit_cost_cents >= (0)::numeric))
);

ALTER TABLE ONLY public.provider_cost_rates FORCE ROW LEVEL SECURITY;


--
-- Name: recipe_instances; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.recipe_instances (
    id text DEFAULT ('hc_rec_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    recipe_key text NOT NULL,
    recipe_version text NOT NULL,
    overrides jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_object_ids jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text,
    livemode boolean DEFAULT true NOT NULL
);

ALTER TABLE ONLY public.recipe_instances FORCE ROW LEVEL SECURITY;


--
-- Name: restore_catchup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.restore_catchup (
    id boolean DEFAULT true NOT NULL,
    set_at timestamp with time zone DEFAULT now() NOT NULL,
    set_by text NOT NULL,
    anchor timestamp with time zone,
    CONSTRAINT restore_catchup_id_check CHECK (id)
);


--
-- Name: stripe_provider_credentials; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.stripe_provider_credentials (
    id text DEFAULT ('hc_spc_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean NOT NULL,
    stripe_account_id text,
    stripe_account_name text,
    secret_key_encrypted text NOT NULL,
    secret_key_last4 text NOT NULL,
    publishable_key text NOT NULL,
    webhook_secret_encrypted text,
    webhook_secret_last4 text,
    verified_at timestamp with time zone,
    last_verified_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    secret_key_prefix text DEFAULT ''::text NOT NULL,
    last_verified_error_kind text,
    CONSTRAINT stripe_provider_credentials_last_verified_error_kind_check CHECK ((last_verified_error_kind = ANY (ARRAY['rejected'::text, 'unavailable'::text])))
);

ALTER TABLE ONLY public.stripe_provider_credentials FORCE ROW LEVEL SECURITY;


--
-- Name: COLUMN stripe_provider_credentials.last_verified_error_kind; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.stripe_provider_credentials.last_verified_error_kind IS 'Kind of the last failed Stripe key check: rejected (Stripe refused the key) or unavailable (Stripe not reached, or a 429/5xx). NULL when the check passed or the row predates migration 0178.';


--
-- Name: stripe_webhook_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.stripe_webhook_events (
    id text DEFAULT ('hc_swe_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    stripe_event_id text NOT NULL,
    event_type text NOT NULL,
    object_type text NOT NULL,
    invoice_id text,
    customer_external_id text,
    payment_intent_id text,
    payment_status text,
    amount_cents bigint,
    currency text,
    failure_message text,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL
);

ALTER TABLE ONLY public.stripe_webhook_events FORCE ROW LEVEL SECURITY;


--
-- Name: subscription_items; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.subscription_items (
    id text DEFAULT ('hc_si_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    subscription_id text NOT NULL,
    plan_id text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    pending_plan_id text,
    pending_plan_effective_at timestamp with time zone,
    plan_changed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT subscription_items_pending_both_or_neither CHECK ((((pending_plan_id IS NULL) AND (pending_plan_effective_at IS NULL)) OR ((pending_plan_id IS NOT NULL) AND (pending_plan_effective_at IS NOT NULL))))
);

ALTER TABLE ONLY public.subscription_items FORCE ROW LEVEL SECURITY;


--
-- Name: subscriptions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.subscriptions (
    id text DEFAULT ('hc_sub_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    code text NOT NULL,
    display_name text NOT NULL,
    customer_id text NOT NULL,
    status text NOT NULL,
    billing_time text DEFAULT 'calendar'::text NOT NULL,
    started_at timestamp with time zone,
    canceled_at timestamp with time zone,
    current_billing_period_start timestamp with time zone,
    current_billing_period_end timestamp with time zone,
    next_billing_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    cancel_at_period_end boolean DEFAULT false NOT NULL,
    billing_anchor_day smallint DEFAULT 0 NOT NULL,
    billing_failed_for timestamp with time zone,
    billing_failure_count integer DEFAULT 0 NOT NULL,
    billing_failed_at timestamp with time zone,
    billing_next_attempt_at timestamp with time zone,
    billing_last_error text,
    CONSTRAINT subscriptions_billing_time_check CHECK ((billing_time = ANY (ARRAY['calendar'::text, 'anniversary'::text]))),
    CONSTRAINT subscriptions_status_check CHECK ((status = ANY (ARRAY['active'::text, 'canceled'::text])))
);

ALTER TABLE ONLY public.subscriptions FORCE ROW LEVEL SECURITY;


--
-- Name: COLUMN subscriptions.billing_failed_for; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.subscriptions.billing_failed_for IS 'The due instant the billing_* failure record is about. The record is live ONLY while this equals next_billing_at on an active row; otherwise the five billing_* columns are stale leftovers. Read them through domain.SubscriptionBillingFailingSQL, never bare.';


--
-- Name: COLUMN subscriptions.billing_next_attempt_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.subscriptions.billing_next_attempt_at IS 'Earliest next billing attempt for a live failure record (application clock). NULL on a live record means parked: nothing retries until POST /v1/subscriptions/{id}/retry-billing.';


--
-- Name: tax_calculations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tax_calculations (
    id text DEFAULT ('hc_tcalc_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    invoice_id text,
    provider text NOT NULL,
    provider_ref text DEFAULT ''::text NOT NULL,
    request jsonb NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT tax_calculations_provider_check CHECK ((provider = ANY (ARRAY['none'::text, 'manual'::text, 'stripe_tax'::text])))
);

ALTER TABLE ONLY public.tax_calculations FORCE ROW LEVEL SECURITY;


--
-- Name: tenant_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tenant_settings (
    tenant_id text NOT NULL,
    default_currency text DEFAULT 'USD'::text NOT NULL,
    timezone text DEFAULT 'UTC'::text NOT NULL,
    invoice_prefix text DEFAULT 'HC'::text NOT NULL,
    net_payment_terms integer DEFAULT 30 NOT NULL,
    company_name text,
    company_email text,
    company_phone text,
    logo_url text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    credit_note_prefix text DEFAULT 'CN'::text NOT NULL,
    tax_name text DEFAULT ''::text NOT NULL,
    tax_inclusive boolean DEFAULT false NOT NULL,
    tax_provider text DEFAULT 'manual'::text NOT NULL,
    tax_id text,
    support_url text,
    invoice_footer text,
    company_address_line1 text,
    company_address_line2 text,
    company_city text,
    company_state text,
    company_postal_code text,
    company_country text,
    default_product_tax_code text DEFAULT 'txcd_10103001'::text NOT NULL,
    tax_on_failure text DEFAULT 'block'::text NOT NULL,
    brand_color text,
    invoice_next_seq_test integer DEFAULT 1 NOT NULL,
    invoice_next_seq_live integer DEFAULT 1 NOT NULL,
    credit_note_next_seq_test integer DEFAULT 1 NOT NULL,
    credit_note_next_seq_live integer DEFAULT 1 NOT NULL,
    tax_rate numeric(7,4) DEFAULT 0 NOT NULL,
    credit_balance_low_threshold_cents bigint,
    topup_credit_valid_days integer,
    CONSTRAINT tenant_settings_tax_on_failure_check CHECK ((tax_on_failure = 'block'::text)),
    CONSTRAINT tenant_settings_tax_provider_check CHECK ((tax_provider = ANY (ARRAY['none'::text, 'manual'::text, 'stripe_tax'::text])))
);

ALTER TABLE ONLY public.tenant_settings FORCE ROW LEVEL SECURITY;


--
-- Name: tenants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tenants (
    id text DEFAULT ('hc_ten_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    name text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT tenants_status_check CHECK ((status = ANY (ARRAY['active'::text, 'suspended'::text, 'deleted'::text])))
);


--
-- Name: usage_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.usage_events (
    id text DEFAULT ('hc_evt_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    customer_id text NOT NULL,
    meter_id text NOT NULL,
    quantity numeric(38,12) DEFAULT 0 NOT NULL,
    properties jsonb DEFAULT '{}'::jsonb NOT NULL,
    idempotency_key text,
    "timestamp" timestamp with time zone DEFAULT now() NOT NULL,
    origin text DEFAULT 'api'::text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    provider_cost_micros bigint,
    provider_cost_source text,
    CONSTRAINT usage_events_cost_source_check CHECK ((provider_cost_source = ANY (ARRAY['table'::text, 'observed'::text, 'not_applicable'::text]))),
    CONSTRAINT usage_events_origin_check CHECK ((origin = ANY (ARRAY['api'::text, 'backfill'::text])))
);

ALTER TABLE ONLY public.usage_events FORCE ROW LEVEL SECURITY;


--
-- Name: usage_held_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.usage_held_events (
    id text NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    source text NOT NULL,
    external_customer_id text NOT NULL,
    event_name text NOT NULL,
    quantity numeric(38,12) NOT NULL,
    properties jsonb DEFAULT '{}'::jsonb NOT NULL,
    idempotency_key text NOT NULL,
    event_at timestamp with time zone NOT NULL,
    observed_cost_micros bigint,
    reason text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'held'::text NOT NULL,
    released_event_id text,
    released_customer_id text,
    resolved_at timestamp with time zone,
    CONSTRAINT usage_held_events_reason_check CHECK ((reason = ANY (ARRAY['customer_not_found'::text, 'meter_not_found'::text]))),
    CONSTRAINT usage_held_events_source_check CHECK ((source = 'litellm'::text)),
    CONSTRAINT usage_held_events_status_check CHECK ((status = ANY (ARRAY['held'::text, 'released'::text, 'discarded'::text])))
);

ALTER TABLE ONLY public.usage_held_events FORCE ROW LEVEL SECURITY;


--
-- Name: user_tenants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_tenants (
    user_id text NOT NULL,
    tenant_id text NOT NULL,
    role text DEFAULT 'owner'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT user_tenants_role_check CHECK ((role = ANY (ARRAY['owner'::text, 'admin'::text, 'member'::text])))
);

ALTER TABLE ONLY public.user_tenants FORCE ROW LEVEL SECURITY;


--
-- Name: users; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.users (
    id text DEFAULT ('hc_usr_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    email public.citext NOT NULL,
    password_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_login_at timestamp with time zone
);


--
-- Name: webhook_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_deliveries (
    id text DEFAULT ('hc_whd_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    webhook_endpoint_id text NOT NULL,
    webhook_event_id text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    http_status_code integer,
    response_body text,
    error_message text,
    attempt_count integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    livemode boolean DEFAULT true NOT NULL,
    CONSTRAINT webhook_deliveries_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'succeeded'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.webhook_deliveries FORCE ROW LEVEL SECURITY;


--
-- Name: webhook_endpoints; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_endpoints (
    id text DEFAULT ('hc_whe_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    url text NOT NULL,
    description text,
    events jsonb DEFAULT '["*"]'::jsonb NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    secret_encrypted text NOT NULL,
    secret_last4 text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    secondary_secret_encrypted text,
    secondary_secret_last4 text,
    secondary_secret_expires_at timestamp with time zone,
    deleted_at timestamp with time zone
);

ALTER TABLE ONLY public.webhook_endpoints FORCE ROW LEVEL SECURITY;


--
-- Name: webhook_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_events (
    id text DEFAULT ('hc_whevt_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    event_type text NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    replay_of_event_id text
);

ALTER TABLE ONLY public.webhook_events FORCE ROW LEVEL SECURITY;


--
-- Name: webhook_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_outbox (
    id text DEFAULT ('hc_whob_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    event_type text NOT NULL,
    payload jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    dispatched_at timestamp with time zone,
    livemode boolean DEFAULT true NOT NULL,
    CONSTRAINT webhook_outbox_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'dispatched'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.webhook_outbox FORCE ROW LEVEL SECURITY;


--
-- Name: api_keys api_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);


--
-- Name: audit_log audit_log_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);


--
-- Name: billing_intervals billing_intervals_no_overlap; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_no_overlap EXCLUDE USING gist (subscription_item_id WITH =, tstzrange(starts_at, COALESCE(ends_at, 'infinity'::timestamp with time zone)) WITH &&);


--
-- Name: billing_intervals billing_intervals_one_open; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_one_open EXCLUDE USING btree (subscription_item_id WITH =) WHERE ((ends_at IS NULL));


--
-- Name: billing_intervals billing_intervals_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_pkey PRIMARY KEY (id);


--
-- Name: billing_provider_connections billing_provider_connections_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_provider_connections
    ADD CONSTRAINT billing_provider_connections_pkey PRIMARY KEY (id);


--
-- Name: checkout_sessions checkout_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.checkout_sessions
    ADD CONSTRAINT checkout_sessions_pkey PRIMARY KEY (id);


--
-- Name: credit_note_line_items credit_note_line_items_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_note_line_items
    ADD CONSTRAINT credit_note_line_items_pkey PRIMARY KEY (id);


--
-- Name: credit_notes credit_notes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_notes
    ADD CONSTRAINT credit_notes_pkey PRIMARY KEY (id);


--
-- Name: credit_notes credit_notes_tenant_id_livemode_credit_note_number_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_notes
    ADD CONSTRAINT credit_notes_tenant_id_livemode_credit_note_number_key UNIQUE (tenant_id, livemode, credit_note_number);


--
-- Name: customer_billing_profiles customer_billing_profiles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_billing_profiles
    ADD CONSTRAINT customer_billing_profiles_pkey PRIMARY KEY (tenant_id, customer_id);


--
-- Name: customer_credit_ledger customer_credit_ledger_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_credit_ledger
    ADD CONSTRAINT customer_credit_ledger_pkey PRIMARY KEY (id);


--
-- Name: customer_portal_magic_links customer_portal_magic_links_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_pkey PRIMARY KEY (id);


--
-- Name: customer_portal_magic_links customer_portal_magic_links_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_token_hash_key UNIQUE (token_hash);


--
-- Name: customer_portal_sessions customer_portal_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_pkey PRIMARY KEY (id);


--
-- Name: customer_portal_sessions customer_portal_sessions_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_token_hash_key UNIQUE (token_hash);


--
-- Name: customer_price_overrides customer_price_overrides_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_pkey PRIMARY KEY (id);


--
-- Name: customers customers_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers
    ADD CONSTRAINT customers_pkey PRIMARY KEY (id);


--
-- Name: customers customers_tenant_id_livemode_external_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers
    ADD CONSTRAINT customers_tenant_id_livemode_external_id_key UNIQUE (tenant_id, livemode, external_id);


--
-- Name: dashboard_sessions dashboard_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dashboard_sessions
    ADD CONSTRAINT dashboard_sessions_pkey PRIMARY KEY (id_hash);


--
-- Name: dunning_policies dunning_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dunning_policies
    ADD CONSTRAINT dunning_policies_pkey PRIMARY KEY (id);


--
-- Name: email_outbox email_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_outbox
    ADD CONSTRAINT email_outbox_pkey PRIMARY KEY (id);


--
-- Name: idempotency_keys idempotency_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT idempotency_keys_pkey PRIMARY KEY (tenant_id, livemode, key);


--
-- Name: invoice_charge_attempts invoice_charge_attempts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_charge_attempts
    ADD CONSTRAINT invoice_charge_attempts_pkey PRIMARY KEY (id);


--
-- Name: invoice_disputes invoice_disputes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_disputes
    ADD CONSTRAINT invoice_disputes_pkey PRIMARY KEY (id);


--
-- Name: invoice_dunning_events invoice_dunning_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_pkey PRIMARY KEY (id);


--
-- Name: invoice_dunning_runs invoice_dunning_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_pkey PRIMARY KEY (id);


--
-- Name: invoice_line_items invoice_line_items_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_line_items
    ADD CONSTRAINT invoice_line_items_pkey PRIMARY KEY (id);


--
-- Name: invoice_stripe_refunds invoice_stripe_refunds_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_stripe_refunds
    ADD CONSTRAINT invoice_stripe_refunds_pkey PRIMARY KEY (id);


--
-- Name: invoices invoices_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoices
    ADD CONSTRAINT invoices_pkey PRIMARY KEY (id);


--
-- Name: invoices invoices_tenant_id_livemode_invoice_number_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoices
    ADD CONSTRAINT invoices_tenant_id_livemode_invoice_number_key UNIQUE (tenant_id, livemode, invoice_number);


--
-- Name: leader_leases leader_leases_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.leader_leases
    ADD CONSTRAINT leader_leases_pkey PRIMARY KEY (role);


--
-- Name: login_throttle login_throttle_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.login_throttle
    ADD CONSTRAINT login_throttle_pkey PRIMARY KEY (subject);


--
-- Name: member_invitations member_invitations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invitations
    ADD CONSTRAINT member_invitations_pkey PRIMARY KEY (id);


--
-- Name: member_invitations member_invitations_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invitations
    ADD CONSTRAINT member_invitations_token_hash_key UNIQUE (token_hash);


--
-- Name: meters meters_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.meters
    ADD CONSTRAINT meters_pkey PRIMARY KEY (id);


--
-- Name: meters meters_tenant_id_livemode_event_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.meters
    ADD CONSTRAINT meters_tenant_id_livemode_event_name_key UNIQUE (tenant_id, livemode, event_name);


--
-- Name: password_reset_tokens password_reset_tokens_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.password_reset_tokens
    ADD CONSTRAINT password_reset_tokens_pkey PRIMARY KEY (id);


--
-- Name: password_reset_tokens password_reset_tokens_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.password_reset_tokens
    ADD CONSTRAINT password_reset_tokens_token_hash_key UNIQUE (token_hash);


--
-- Name: payment_methods payment_methods_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_methods
    ADD CONSTRAINT payment_methods_pkey PRIMARY KEY (id);


--
-- Name: payment_methods payment_methods_tenant_id_livemode_stripe_payment_method_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_methods
    ADD CONSTRAINT payment_methods_tenant_id_livemode_stripe_payment_method_id_key UNIQUE (tenant_id, livemode, stripe_payment_method_id);


--
-- Name: payment_update_tokens payment_update_tokens_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_pkey PRIMARY KEY (id);


--
-- Name: plan_price_versions plan_price_versions_at; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_price_versions
    ADD CONSTRAINT plan_price_versions_at UNIQUE (price_id, valid_from);


--
-- Name: plan_price_versions plan_price_versions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_price_versions
    ADD CONSTRAINT plan_price_versions_pkey PRIMARY KEY (id);


--
-- Name: plan_prices plan_prices_identity; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_prices
    ADD CONSTRAINT plan_prices_identity UNIQUE (tenant_id, plan_id, meter_id, dimension_match);


--
-- Name: plan_prices plan_prices_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_prices
    ADD CONSTRAINT plan_prices_pkey PRIMARY KEY (id);


--
-- Name: plans plans_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plans
    ADD CONSTRAINT plans_pkey PRIMARY KEY (id);


--
-- Name: plans plans_tenant_id_livemode_code_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plans
    ADD CONSTRAINT plans_tenant_id_livemode_code_key UNIQUE (tenant_id, livemode, code);


--
-- Name: provider_cost_rates provider_cost_rates_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_cost_rates
    ADD CONSTRAINT provider_cost_rates_pkey PRIMARY KEY (id);


--
-- Name: recipe_instances recipe_instances_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recipe_instances
    ADD CONSTRAINT recipe_instances_pkey PRIMARY KEY (id);


--
-- Name: recipe_instances recipe_instances_tenant_livemode_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recipe_instances
    ADD CONSTRAINT recipe_instances_tenant_livemode_key_key UNIQUE (tenant_id, livemode, recipe_key);


--
-- Name: restore_catchup restore_catchup_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.restore_catchup
    ADD CONSTRAINT restore_catchup_pkey PRIMARY KEY (id);


--
-- Name: stripe_provider_credentials stripe_provider_credentials_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_provider_credentials
    ADD CONSTRAINT stripe_provider_credentials_pkey PRIMARY KEY (id);


--
-- Name: stripe_provider_credentials stripe_provider_credentials_tenant_id_livemode_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_provider_credentials
    ADD CONSTRAINT stripe_provider_credentials_tenant_id_livemode_key UNIQUE (tenant_id, livemode);


--
-- Name: stripe_webhook_events stripe_webhook_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_webhook_events
    ADD CONSTRAINT stripe_webhook_events_pkey PRIMARY KEY (id);


--
-- Name: stripe_webhook_events stripe_webhook_events_tenant_id_livemode_stripe_event_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_webhook_events
    ADD CONSTRAINT stripe_webhook_events_tenant_id_livemode_stripe_event_id_key UNIQUE (tenant_id, livemode, stripe_event_id);


--
-- Name: subscription_items subscription_items_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscription_items
    ADD CONSTRAINT subscription_items_pkey PRIMARY KEY (id);


--
-- Name: subscriptions subscriptions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_pkey PRIMARY KEY (id);


--
-- Name: subscriptions subscriptions_tenant_id_livemode_code_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_tenant_id_livemode_code_key UNIQUE (tenant_id, livemode, code);


--
-- Name: tax_calculations tax_calculations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tax_calculations
    ADD CONSTRAINT tax_calculations_pkey PRIMARY KEY (id);


--
-- Name: tenant_settings tenant_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tenant_settings
    ADD CONSTRAINT tenant_settings_pkey PRIMARY KEY (tenant_id);


--
-- Name: tenants tenants_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tenants
    ADD CONSTRAINT tenants_pkey PRIMARY KEY (id);


--
-- Name: usage_events usage_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_events
    ADD CONSTRAINT usage_events_pkey PRIMARY KEY (id);


--
-- Name: usage_events usage_events_tenant_id_livemode_idempotency_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_events
    ADD CONSTRAINT usage_events_tenant_id_livemode_idempotency_key_key UNIQUE (tenant_id, livemode, idempotency_key);


--
-- Name: usage_held_events usage_held_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_held_events
    ADD CONSTRAINT usage_held_events_pkey PRIMARY KEY (id);


--
-- Name: usage_held_events usage_held_events_tenant_id_livemode_idempotency_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_held_events
    ADD CONSTRAINT usage_held_events_tenant_id_livemode_idempotency_key_key UNIQUE (tenant_id, livemode, idempotency_key);


--
-- Name: user_tenants user_tenants_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_tenants
    ADD CONSTRAINT user_tenants_pkey PRIMARY KEY (user_id, tenant_id);


--
-- Name: users users_email_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_email_key UNIQUE (email);


--
-- Name: users users_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);


--
-- Name: webhook_deliveries webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_pkey PRIMARY KEY (id);


--
-- Name: webhook_endpoints webhook_endpoints_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT webhook_endpoints_pkey PRIMARY KEY (id);


--
-- Name: webhook_events webhook_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_events
    ADD CONSTRAINT webhook_events_pkey PRIMARY KEY (id);


--
-- Name: webhook_outbox webhook_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_outbox
    ADD CONSTRAINT webhook_outbox_pkey PRIMARY KEY (id);


--
-- Name: api_keys_key_prefix_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX api_keys_key_prefix_key ON public.api_keys USING btree (key_prefix);


--
-- Name: customer_price_overrides_active; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX customer_price_overrides_active ON public.customer_price_overrides USING btree (tenant_id, customer_id, price_id) WHERE active;


--
-- Name: customer_price_overrides_price; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX customer_price_overrides_price ON public.customer_price_overrides USING btree (tenant_id, price_id);


--
-- Name: idx_audit_log_action; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_log_action ON public.audit_log USING btree (tenant_id, livemode, action, created_at DESC, id DESC);


--
-- Name: idx_audit_log_actor; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_log_actor ON public.audit_log USING btree (tenant_id, livemode, actor_id, created_at DESC, id DESC);


--
-- Name: idx_audit_log_resource_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_log_resource_id ON public.audit_log USING btree (tenant_id, livemode, resource_id, created_at DESC, id DESC);


--
-- Name: idx_audit_log_resource_v2; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_log_resource_v2 ON public.audit_log USING btree (tenant_id, livemode, resource_type, resource_id, created_at DESC, id DESC);


--
-- Name: idx_audit_log_tenant_read; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_log_tenant_read ON public.audit_log USING btree (tenant_id, livemode, created_at DESC, id DESC);


--
-- Name: idx_biv_sub_range; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_biv_sub_range ON public.billing_intervals USING btree (subscription_id, starts_at);


--
-- Name: idx_checkout_sessions_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_checkout_sessions_invoice ON public.checkout_sessions USING btree (invoice_id);


--
-- Name: idx_checkout_sessions_one_open_per_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_checkout_sessions_one_open_per_invoice ON public.checkout_sessions USING btree (invoice_id) WHERE (status = 'open'::text);


--
-- Name: idx_checkout_sessions_stripe_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_checkout_sessions_stripe_id ON public.checkout_sessions USING btree (stripe_session_id) WHERE (stripe_session_id IS NOT NULL);


--
-- Name: idx_credit_ledger_active_grants; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_ledger_active_grants ON public.customer_credit_ledger USING btree (tenant_id, customer_id, expires_at, created_at) WHERE ((entry_type = 'grant'::text) AND (consumed_cents < amount_cents));


--
-- Name: idx_credit_ledger_commit_fund_dedup; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_credit_ledger_commit_fund_dedup ON public.customer_credit_ledger USING btree (tenant_id, source_invoice_id) WHERE ((source_invoice_id IS NOT NULL) AND (grant_kind = 'commit'::text));


--
-- Name: idx_credit_ledger_credit_note_dedup; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_credit_ledger_credit_note_dedup ON public.customer_credit_ledger USING btree (tenant_id, source_credit_note_id) WHERE (source_credit_note_id IS NOT NULL);


--
-- Name: idx_credit_ledger_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_ledger_customer ON public.customer_credit_ledger USING btree (tenant_id, customer_id, created_at);


--
-- Name: idx_credit_ledger_reversal_dedup; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_credit_ledger_reversal_dedup ON public.customer_credit_ledger USING btree (tenant_id, source_invoice_reversal_id) WHERE (source_invoice_reversal_id IS NOT NULL);


--
-- Name: idx_credit_notes_invoice_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_notes_invoice_id ON public.credit_notes USING btree (invoice_id);


--
-- Name: idx_credit_notes_stripe_refund_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_notes_stripe_refund_id ON public.credit_notes USING btree (stripe_refund_id) WHERE ((stripe_refund_id IS NOT NULL) AND (stripe_refund_id <> ''::text));


--
-- Name: idx_credit_notes_tax_reversal_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_notes_tax_reversal_pending ON public.credit_notes USING btree (updated_at) WHERE tax_reversal_pending;


--
-- Name: idx_customer_portal_magic_links_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_customer_portal_magic_links_customer ON public.customer_portal_magic_links USING btree (tenant_id, livemode, customer_id, created_at DESC) WHERE (used_at IS NULL);


--
-- Name: idx_customer_portal_magic_links_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_customer_portal_magic_links_expires ON public.customer_portal_magic_links USING btree (expires_at) WHERE (used_at IS NULL);


--
-- Name: idx_customer_portal_sessions_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_customer_portal_sessions_customer ON public.customer_portal_sessions USING btree (tenant_id, livemode, customer_id, created_at DESC);


--
-- Name: idx_customer_portal_sessions_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_customer_portal_sessions_expires ON public.customer_portal_sessions USING btree (expires_at) WHERE (revoked_at IS NULL);


--
-- Name: idx_customers_cost_dashboard_token_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_customers_cost_dashboard_token_hash ON public.customers USING btree (cost_dashboard_token_hash) WHERE (cost_dashboard_token_hash IS NOT NULL);


--
-- Name: idx_customers_email_bidx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_customers_email_bidx ON public.customers USING btree (email_bidx) WHERE (email_bidx IS NOT NULL);


--
-- Name: idx_customers_stripe_customer_id_unique; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_customers_stripe_customer_id_unique ON public.customers USING btree (tenant_id, livemode, stripe_customer_id) WHERE ((stripe_customer_id IS NOT NULL) AND (stripe_customer_id <> ''::text));


--
-- Name: idx_dashboard_sessions_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dashboard_sessions_expires ON public.dashboard_sessions USING btree (expires_at) WHERE (revoked_at IS NULL);


--
-- Name: idx_dashboard_sessions_user; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dashboard_sessions_user ON public.dashboard_sessions USING btree (user_id) WHERE (revoked_at IS NULL);


--
-- Name: idx_dunning_policies_one_per_mode; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_dunning_policies_one_per_mode ON public.dunning_policies USING btree (tenant_id, livemode);


--
-- Name: idx_dunning_runs_due; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dunning_runs_due ON public.invoice_dunning_runs USING btree (tenant_id, state, next_action_at) WHERE (state = ANY (ARRAY['active'::text, 'escalated'::text]));


--
-- Name: idx_dunning_runs_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dunning_runs_invoice ON public.invoice_dunning_runs USING btree (tenant_id, invoice_id);


--
-- Name: idx_dunning_runs_one_per_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_dunning_runs_one_per_invoice ON public.invoice_dunning_runs USING btree (tenant_id, invoice_id);


--
-- Name: idx_email_outbox_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_email_outbox_pending ON public.email_outbox USING btree (next_attempt_at) WHERE (status = 'pending'::text);


--
-- Name: idx_email_outbox_tenant_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_email_outbox_tenant_status ON public.email_outbox USING btree (tenant_id, status, created_at DESC);


--
-- Name: idx_idempotency_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_idempotency_expires ON public.idempotency_keys USING btree (expires_at);


--
-- Name: idx_invoice_disputes_credit_note; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoice_disputes_credit_note ON public.invoice_disputes USING btree (credit_note_id) WHERE (credit_note_id IS NOT NULL);


--
-- Name: idx_invoices_auto_charge; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_auto_charge ON public.invoices USING btree (auto_charge_pending) WHERE ((auto_charge_pending = true) AND (payment_status = 'pending'::text));


--
-- Name: idx_invoices_billing_period_dedup; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_invoices_billing_period_dedup ON public.invoices USING btree (tenant_id, subscription_id, billing_period_start, billing_period_end) WHERE ((status <> 'voided'::text) AND (billing_reason IS DISTINCT FROM 'subscription_update'::text) AND (billing_reason IS DISTINCT FROM 'manual'::text));


--
-- Name: idx_invoices_provider_sync_inflight; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_provider_sync_inflight ON public.invoices USING btree (provider_synced_at NULLS FIRST, updated_at) WHERE (payment_status = ANY (ARRAY['processing'::text, 'unknown'::text]));


--
-- Name: idx_invoices_public_token_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_invoices_public_token_hash ON public.invoices USING btree (public_token_hash) WHERE (public_token_hash IS NOT NULL);


--
-- Name: idx_invoices_tax_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tax_pending ON public.invoices USING btree (tenant_id, tax_status, tax_error_code) WHERE (tax_status = ANY (ARRAY['pending'::text, 'failed'::text]));


--
-- Name: idx_invoices_tax_retry_due; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tax_retry_due ON public.invoices USING btree (tenant_id, tax_next_retry_at NULLS FIRST) WHERE ((status = 'draft'::text) AND (tax_status = ANY (ARRAY['pending'::text, 'failed'::text])));


--
-- Name: idx_invoices_tax_status_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tax_status_pending ON public.invoices USING btree (tenant_id, tax_deferred_at) WHERE (tax_status = ANY (ARRAY['pending'::text, 'failed'::text]));


--
-- Name: idx_invoices_tenant_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_created ON public.invoices USING btree (tenant_id, created_at DESC);


--
-- Name: idx_invoices_tenant_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_customer ON public.invoices USING btree (tenant_id, customer_id);


--
-- Name: idx_invoices_tenant_due_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_due_at ON public.invoices USING btree (tenant_id, due_at) WHERE (due_at IS NOT NULL);


--
-- Name: idx_invoices_tenant_payment_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_payment_status ON public.invoices USING btree (tenant_id, payment_status);


--
-- Name: idx_invoices_tenant_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_status ON public.invoices USING btree (tenant_id, status);


--
-- Name: idx_invoices_tenant_subscription; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_invoices_tenant_subscription ON public.invoices USING btree (tenant_id, subscription_id);


--
-- Name: idx_line_items_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_line_items_invoice ON public.invoice_line_items USING btree (invoice_id);


--
-- Name: idx_login_throttle_last_attempt; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_login_throttle_last_attempt ON public.login_throttle USING btree (last_attempt_at);


--
-- Name: idx_member_invitations_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_member_invitations_pending ON public.member_invitations USING btree (tenant_id, email) WHERE ((accepted_at IS NULL) AND (revoked_at IS NULL));


--
-- Name: idx_member_invitations_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_member_invitations_tenant ON public.member_invitations USING btree (tenant_id);


--
-- Name: idx_password_reset_tokens_user; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_password_reset_tokens_user ON public.password_reset_tokens USING btree (user_id);


--
-- Name: idx_payment_methods_active_fingerprint; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_payment_methods_active_fingerprint ON public.payment_methods USING btree (tenant_id, livemode, customer_id, card_fingerprint) WHERE ((detached_at IS NULL) AND (card_fingerprint IS NOT NULL));


--
-- Name: idx_payment_methods_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_payment_methods_customer ON public.payment_methods USING btree (tenant_id, livemode, customer_id, detached_at);


--
-- Name: idx_payment_tokens_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_payment_tokens_expires ON public.payment_update_tokens USING btree (expires_at);


--
-- Name: idx_payment_tokens_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_payment_tokens_hash ON public.payment_update_tokens USING btree (token_hash) WHERE (used_at IS NULL);


--
-- Name: idx_provider_cost_rates_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_provider_cost_rates_key ON public.provider_cost_rates USING btree (tenant_id, livemode, provider, model, token_type);


--
-- Name: idx_recipe_instances_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_recipe_instances_tenant ON public.recipe_instances USING btree (tenant_id, created_at DESC);


--
-- Name: idx_stripe_provider_credentials_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_stripe_provider_credentials_tenant ON public.stripe_provider_credentials USING btree (tenant_id);


--
-- Name: idx_subscription_items_live; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_subscription_items_live ON public.subscription_items USING btree (subscription_id) WHERE (deleted_at IS NULL);


--
-- Name: idx_subscription_items_pending_due; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_subscription_items_pending_due ON public.subscription_items USING btree (pending_plan_effective_at) WHERE (pending_plan_id IS NOT NULL);


--
-- Name: idx_subscription_items_plan; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_subscription_items_plan ON public.subscription_items USING btree (tenant_id, livemode, plan_id);


--
-- Name: idx_subscription_items_subscription; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_subscription_items_subscription ON public.subscription_items USING btree (subscription_id);


--
-- Name: idx_subscriptions_next_billing; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_subscriptions_next_billing ON public.subscriptions USING btree (next_billing_at, status) WHERE (status = 'active'::text);


--
-- Name: idx_tax_calculations_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tax_calculations_invoice ON public.tax_calculations USING btree (invoice_id) WHERE (invoice_id IS NOT NULL);


--
-- Name: idx_tax_calculations_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tax_calculations_tenant ON public.tax_calculations USING btree (tenant_id, created_at DESC);


--
-- Name: idx_usage_events_customer_meter; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_usage_events_customer_meter ON public.usage_events USING btree (tenant_id, customer_id, meter_id, "timestamp");


--
-- Name: idx_usage_events_properties_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_usage_events_properties_gin ON public.usage_events USING gin (properties);


--
-- Name: idx_usage_events_tenant_time; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_usage_events_tenant_time ON public.usage_events USING btree (tenant_id, "timestamp");


--
-- Name: idx_user_tenants_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_tenants_tenant ON public.user_tenants USING btree (tenant_id);


--
-- Name: idx_webhook_deliveries_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_deliveries_pending ON public.webhook_deliveries USING btree (status, next_retry_at) WHERE (status = 'pending'::text);


--
-- Name: idx_webhook_events_replay_of; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_events_replay_of ON public.webhook_events USING btree (replay_of_event_id) WHERE (replay_of_event_id IS NOT NULL);


--
-- Name: idx_webhook_events_tenant; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_events_tenant ON public.webhook_events USING btree (tenant_id, created_at DESC);


--
-- Name: idx_webhook_outbox_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_outbox_pending ON public.webhook_outbox USING btree (next_attempt_at) WHERE (status = 'pending'::text);


--
-- Name: idx_webhook_outbox_tenant_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_outbox_tenant_status ON public.webhook_outbox USING btree (tenant_id, status, created_at DESC);


--
-- Name: invoice_charge_attempts_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX invoice_charge_attempts_invoice ON public.invoice_charge_attempts USING btree (tenant_id, invoice_id);


--
-- Name: invoice_charge_attempts_pi; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX invoice_charge_attempts_pi ON public.invoice_charge_attempts USING btree (tenant_id, stripe_payment_intent_id) WHERE (stripe_payment_intent_id <> ''::text);


--
-- Name: invoice_disputes_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX invoice_disputes_invoice ON public.invoice_disputes USING btree (tenant_id, invoice_id);


--
-- Name: invoice_disputes_stripe_dispute; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX invoice_disputes_stripe_dispute ON public.invoice_disputes USING btree (tenant_id, stripe_dispute_id);


--
-- Name: invoice_stripe_refunds_invoice; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX invoice_stripe_refunds_invoice ON public.invoice_stripe_refunds USING btree (tenant_id, invoice_id);


--
-- Name: invoice_stripe_refunds_stripe_refund; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX invoice_stripe_refunds_stripe_refund ON public.invoice_stripe_refunds USING btree (tenant_id, stripe_refund_id);


--
-- Name: plan_prices_meter; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX plan_prices_meter ON public.plan_prices USING btree (tenant_id, meter_id);


--
-- Name: subscription_items_subscription_id_plan_id_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX subscription_items_subscription_id_plan_id_key ON public.subscription_items USING btree (subscription_id, plan_id) WHERE (deleted_at IS NULL);


--
-- Name: uniq_payment_methods_default_per_customer; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_payment_methods_default_per_customer ON public.payment_methods USING btree (tenant_id, livemode, customer_id) WHERE ((is_default = true) AND (detached_at IS NULL));


--
-- Name: usage_held_events_open; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX usage_held_events_open ON public.usage_held_events USING btree (tenant_id, livemode, status, external_customer_id);


--
-- Name: audit_log audit_log_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER audit_log_immutable_trg BEFORE DELETE OR UPDATE ON public.audit_log FOR EACH ROW EXECUTE FUNCTION public.audit_log_immutable();


--
-- Name: audit_log audit_log_immutable_truncate_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER audit_log_immutable_truncate_trg BEFORE TRUNCATE ON public.audit_log FOR EACH STATEMENT EXECUTE FUNCTION public.audit_log_immutable();


--
-- Name: subscription_items keep_subscription_item_rows; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER keep_subscription_item_rows AFTER DELETE OR UPDATE OF deleted_at ON public.subscription_items FOR EACH ROW EXECUTE FUNCTION public.keep_subscription_item_rows();


--
-- Name: api_keys set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.api_keys FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: audit_log set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.audit_log FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: billing_intervals set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.billing_intervals FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: billing_provider_connections set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.billing_provider_connections FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: credit_note_line_items set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.credit_note_line_items FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: credit_notes set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.credit_notes FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customer_billing_profiles set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_billing_profiles FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customer_credit_ledger set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_credit_ledger FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customer_portal_magic_links set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_portal_magic_links FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customer_portal_sessions set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_portal_sessions FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customer_price_overrides set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_price_overrides FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: customers set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.customers FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: dunning_policies set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.dunning_policies FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: email_outbox set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.email_outbox FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: idempotency_keys set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.idempotency_keys FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_charge_attempts set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_charge_attempts FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_disputes set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_disputes FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_dunning_events set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_dunning_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_dunning_runs set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_dunning_runs FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_line_items set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_line_items FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoice_stripe_refunds set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoice_stripe_refunds FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: invoices set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.invoices FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: meters set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.meters FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: payment_methods set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.payment_methods FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: payment_update_tokens set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.payment_update_tokens FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: plan_price_versions set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.plan_price_versions FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: plan_prices set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.plan_prices FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: plans set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.plans FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: provider_cost_rates set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.provider_cost_rates FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: recipe_instances set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.recipe_instances FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: stripe_webhook_events set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.stripe_webhook_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: subscription_items set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.subscription_items FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: subscriptions set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.subscriptions FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: usage_events set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.usage_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: usage_held_events set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.usage_held_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: webhook_deliveries set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: webhook_endpoints set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: webhook_events set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.webhook_events FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: webhook_outbox set_livemode; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_livemode BEFORE INSERT ON public.webhook_outbox FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();


--
-- Name: api_keys api_keys_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: audit_log audit_log_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: billing_intervals billing_intervals_plan_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_plan_id_fkey FOREIGN KEY (plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT;


--
-- Name: billing_intervals billing_intervals_subscription_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE CASCADE;


--
-- Name: billing_intervals billing_intervals_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_intervals
    ADD CONSTRAINT billing_intervals_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: billing_provider_connections billing_provider_connections_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.billing_provider_connections
    ADD CONSTRAINT billing_provider_connections_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: checkout_sessions checkout_sessions_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.checkout_sessions
    ADD CONSTRAINT checkout_sessions_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE CASCADE;


--
-- Name: checkout_sessions checkout_sessions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.checkout_sessions
    ADD CONSTRAINT checkout_sessions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: credit_note_line_items credit_note_line_items_credit_note_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_note_line_items
    ADD CONSTRAINT credit_note_line_items_credit_note_id_fkey FOREIGN KEY (credit_note_id) REFERENCES public.credit_notes(id) ON DELETE RESTRICT;


--
-- Name: credit_note_line_items credit_note_line_items_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_note_line_items
    ADD CONSTRAINT credit_note_line_items_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: credit_notes credit_notes_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_notes
    ADD CONSTRAINT credit_notes_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: credit_notes credit_notes_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_notes
    ADD CONSTRAINT credit_notes_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;


--
-- Name: credit_notes credit_notes_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_notes
    ADD CONSTRAINT credit_notes_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customer_billing_profiles customer_billing_profiles_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_billing_profiles
    ADD CONSTRAINT customer_billing_profiles_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: customer_billing_profiles customer_billing_profiles_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_billing_profiles
    ADD CONSTRAINT customer_billing_profiles_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customer_credit_ledger customer_credit_ledger_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_credit_ledger
    ADD CONSTRAINT customer_credit_ledger_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: customer_credit_ledger customer_credit_ledger_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_credit_ledger
    ADD CONSTRAINT customer_credit_ledger_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customer_portal_magic_links customer_portal_magic_links_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE CASCADE;


--
-- Name: customer_portal_magic_links customer_portal_magic_links_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_magic_links
    ADD CONSTRAINT customer_portal_magic_links_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customer_portal_sessions customer_portal_sessions_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE CASCADE;


--
-- Name: customer_portal_sessions customer_portal_sessions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_portal_sessions
    ADD CONSTRAINT customer_portal_sessions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customer_price_overrides customer_price_overrides_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: customer_price_overrides customer_price_overrides_price_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_price_id_fkey FOREIGN KEY (price_id) REFERENCES public.plan_prices(id) ON DELETE RESTRICT;


--
-- Name: customer_price_overrides customer_price_overrides_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: customers customers_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers
    ADD CONSTRAINT customers_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: dashboard_sessions dashboard_sessions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dashboard_sessions
    ADD CONSTRAINT dashboard_sessions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: dashboard_sessions dashboard_sessions_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dashboard_sessions
    ADD CONSTRAINT dashboard_sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;


--
-- Name: dunning_policies dunning_policies_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dunning_policies
    ADD CONSTRAINT dunning_policies_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: email_outbox email_outbox_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_outbox
    ADD CONSTRAINT email_outbox_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_charge_attempts invoice_charge_attempts_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_charge_attempts
    ADD CONSTRAINT invoice_charge_attempts_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE CASCADE;


--
-- Name: invoice_charge_attempts invoice_charge_attempts_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_charge_attempts
    ADD CONSTRAINT invoice_charge_attempts_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_disputes invoice_disputes_credit_note_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_disputes
    ADD CONSTRAINT invoice_disputes_credit_note_id_fkey FOREIGN KEY (credit_note_id) REFERENCES public.credit_notes(id) ON DELETE RESTRICT;


--
-- Name: invoice_disputes invoice_disputes_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_disputes
    ADD CONSTRAINT invoice_disputes_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE CASCADE;


--
-- Name: invoice_disputes invoice_disputes_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_disputes
    ADD CONSTRAINT invoice_disputes_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_dunning_events invoice_dunning_events_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;


--
-- Name: invoice_dunning_events invoice_dunning_events_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.invoice_dunning_runs(id) ON DELETE RESTRICT;


--
-- Name: invoice_dunning_events invoice_dunning_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_events
    ADD CONSTRAINT invoice_dunning_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_dunning_runs invoice_dunning_runs_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;


--
-- Name: invoice_dunning_runs invoice_dunning_runs_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_dunning_runs
    ADD CONSTRAINT invoice_dunning_runs_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_line_items invoice_line_items_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_line_items
    ADD CONSTRAINT invoice_line_items_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;


--
-- Name: invoice_line_items invoice_line_items_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_line_items
    ADD CONSTRAINT invoice_line_items_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoice_stripe_refunds invoice_stripe_refunds_credit_note_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_stripe_refunds
    ADD CONSTRAINT invoice_stripe_refunds_credit_note_id_fkey FOREIGN KEY (credit_note_id) REFERENCES public.credit_notes(id) ON DELETE RESTRICT;


--
-- Name: invoice_stripe_refunds invoice_stripe_refunds_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_stripe_refunds
    ADD CONSTRAINT invoice_stripe_refunds_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE CASCADE;


--
-- Name: invoice_stripe_refunds invoice_stripe_refunds_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoice_stripe_refunds
    ADD CONSTRAINT invoice_stripe_refunds_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: invoices invoices_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoices
    ADD CONSTRAINT invoices_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: invoices invoices_subscription_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoices
    ADD CONSTRAINT invoices_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE RESTRICT;


--
-- Name: invoices invoices_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invoices
    ADD CONSTRAINT invoices_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: member_invitations member_invitations_invited_by_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invitations
    ADD CONSTRAINT member_invitations_invited_by_user_id_fkey FOREIGN KEY (invited_by_user_id) REFERENCES public.users(id) ON DELETE CASCADE;


--
-- Name: member_invitations member_invitations_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invitations
    ADD CONSTRAINT member_invitations_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: meters meters_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.meters
    ADD CONSTRAINT meters_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: password_reset_tokens password_reset_tokens_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.password_reset_tokens
    ADD CONSTRAINT password_reset_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;


--
-- Name: payment_methods payment_methods_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_methods
    ADD CONSTRAINT payment_methods_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE CASCADE;


--
-- Name: payment_methods payment_methods_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_methods
    ADD CONSTRAINT payment_methods_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: payment_update_tokens payment_update_tokens_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: payment_update_tokens payment_update_tokens_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id) ON DELETE RESTRICT;


--
-- Name: payment_update_tokens payment_update_tokens_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.payment_update_tokens
    ADD CONSTRAINT payment_update_tokens_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: plan_price_versions plan_price_versions_price_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_price_versions
    ADD CONSTRAINT plan_price_versions_price_id_fkey FOREIGN KEY (price_id) REFERENCES public.plan_prices(id) ON DELETE RESTRICT;


--
-- Name: plan_price_versions plan_price_versions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_price_versions
    ADD CONSTRAINT plan_price_versions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: plan_prices plan_prices_meter_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_prices
    ADD CONSTRAINT plan_prices_meter_id_fkey FOREIGN KEY (meter_id) REFERENCES public.meters(id) ON DELETE RESTRICT;


--
-- Name: plan_prices plan_prices_plan_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_prices
    ADD CONSTRAINT plan_prices_plan_id_fkey FOREIGN KEY (plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT;


--
-- Name: plan_prices plan_prices_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plan_prices
    ADD CONSTRAINT plan_prices_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: plans plans_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plans
    ADD CONSTRAINT plans_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: provider_cost_rates provider_cost_rates_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_cost_rates
    ADD CONSTRAINT provider_cost_rates_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: recipe_instances recipe_instances_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recipe_instances
    ADD CONSTRAINT recipe_instances_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: stripe_provider_credentials stripe_provider_credentials_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_provider_credentials
    ADD CONSTRAINT stripe_provider_credentials_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: stripe_webhook_events stripe_webhook_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.stripe_webhook_events
    ADD CONSTRAINT stripe_webhook_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: subscription_items subscription_items_pending_plan_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscription_items
    ADD CONSTRAINT subscription_items_pending_plan_id_fkey FOREIGN KEY (pending_plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT;


--
-- Name: subscription_items subscription_items_plan_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscription_items
    ADD CONSTRAINT subscription_items_plan_id_fkey FOREIGN KEY (plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT;


--
-- Name: subscription_items subscription_items_subscription_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscription_items
    ADD CONSTRAINT subscription_items_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE CASCADE;


--
-- Name: subscription_items subscription_items_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscription_items
    ADD CONSTRAINT subscription_items_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: subscriptions subscriptions_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: subscriptions subscriptions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: tax_calculations tax_calculations_invoice_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tax_calculations
    ADD CONSTRAINT tax_calculations_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES public.invoices(id);


--
-- Name: tax_calculations tax_calculations_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tax_calculations
    ADD CONSTRAINT tax_calculations_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id);


--
-- Name: tenant_settings tenant_settings_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tenant_settings
    ADD CONSTRAINT tenant_settings_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: usage_events usage_events_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_events
    ADD CONSTRAINT usage_events_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;


--
-- Name: usage_events usage_events_meter_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_events
    ADD CONSTRAINT usage_events_meter_id_fkey FOREIGN KEY (meter_id) REFERENCES public.meters(id) ON DELETE RESTRICT;


--
-- Name: usage_events usage_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_events
    ADD CONSTRAINT usage_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: usage_held_events usage_held_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.usage_held_events
    ADD CONSTRAINT usage_held_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: user_tenants user_tenants_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_tenants
    ADD CONSTRAINT user_tenants_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;


--
-- Name: user_tenants user_tenants_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_tenants
    ADD CONSTRAINT user_tenants_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;


--
-- Name: webhook_deliveries webhook_deliveries_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: webhook_deliveries webhook_deliveries_webhook_endpoint_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_webhook_endpoint_id_fkey FOREIGN KEY (webhook_endpoint_id) REFERENCES public.webhook_endpoints(id) ON DELETE RESTRICT;


--
-- Name: webhook_deliveries webhook_deliveries_webhook_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_webhook_event_id_fkey FOREIGN KEY (webhook_event_id) REFERENCES public.webhook_events(id) ON DELETE RESTRICT;


--
-- Name: webhook_endpoints webhook_endpoints_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT webhook_endpoints_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: webhook_events webhook_events_replay_of_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_events
    ADD CONSTRAINT webhook_events_replay_of_event_id_fkey FOREIGN KEY (replay_of_event_id) REFERENCES public.webhook_events(id) ON DELETE SET NULL;


--
-- Name: webhook_events webhook_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_events
    ADD CONSTRAINT webhook_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: webhook_outbox webhook_outbox_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_outbox
    ADD CONSTRAINT webhook_outbox_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;


--
-- Name: api_keys; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.api_keys ENABLE ROW LEVEL SECURITY;

--
-- Name: audit_log; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.audit_log ENABLE ROW LEVEL SECURITY;

--
-- Name: billing_intervals; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.billing_intervals ENABLE ROW LEVEL SECURITY;

--
-- Name: billing_provider_connections; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.billing_provider_connections ENABLE ROW LEVEL SECURITY;

--
-- Name: checkout_sessions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.checkout_sessions ENABLE ROW LEVEL SECURITY;

--
-- Name: credit_note_line_items; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.credit_note_line_items ENABLE ROW LEVEL SECURITY;

--
-- Name: credit_notes; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.credit_notes ENABLE ROW LEVEL SECURITY;

--
-- Name: customer_billing_profiles; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customer_billing_profiles ENABLE ROW LEVEL SECURITY;

--
-- Name: customer_credit_ledger; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customer_credit_ledger ENABLE ROW LEVEL SECURITY;

--
-- Name: customer_portal_magic_links; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customer_portal_magic_links ENABLE ROW LEVEL SECURITY;

--
-- Name: customer_portal_sessions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customer_portal_sessions ENABLE ROW LEVEL SECURITY;

--
-- Name: customer_price_overrides; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customer_price_overrides ENABLE ROW LEVEL SECURITY;

--
-- Name: customers; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.customers ENABLE ROW LEVEL SECURITY;

--
-- Name: dashboard_sessions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dashboard_sessions ENABLE ROW LEVEL SECURITY;

--
-- Name: dunning_policies; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dunning_policies ENABLE ROW LEVEL SECURITY;

--
-- Name: email_outbox; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.email_outbox ENABLE ROW LEVEL SECURITY;

--
-- Name: idempotency_keys; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.idempotency_keys ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_charge_attempts; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_charge_attempts ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_disputes; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_disputes ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_dunning_events; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_dunning_events ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_dunning_runs; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_dunning_runs ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_line_items; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_line_items ENABLE ROW LEVEL SECURITY;

--
-- Name: invoice_stripe_refunds; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoice_stripe_refunds ENABLE ROW LEVEL SECURITY;

--
-- Name: invoices; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.invoices ENABLE ROW LEVEL SECURITY;

--
-- Name: member_invitations; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.member_invitations ENABLE ROW LEVEL SECURITY;

--
-- Name: meters; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.meters ENABLE ROW LEVEL SECURITY;

--
-- Name: payment_methods; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.payment_methods ENABLE ROW LEVEL SECURITY;

--
-- Name: payment_update_tokens; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.payment_update_tokens ENABLE ROW LEVEL SECURITY;

--
-- Name: plan_price_versions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.plan_price_versions ENABLE ROW LEVEL SECURITY;

--
-- Name: plan_prices; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.plan_prices ENABLE ROW LEVEL SECURITY;

--
-- Name: plans; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.plans ENABLE ROW LEVEL SECURITY;

--
-- Name: provider_cost_rates; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.provider_cost_rates ENABLE ROW LEVEL SECURITY;

--
-- Name: recipe_instances; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.recipe_instances ENABLE ROW LEVEL SECURITY;

--
-- Name: stripe_provider_credentials; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.stripe_provider_credentials ENABLE ROW LEVEL SECURITY;

--
-- Name: stripe_webhook_events; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.stripe_webhook_events ENABLE ROW LEVEL SECURITY;

--
-- Name: subscription_items; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.subscription_items ENABLE ROW LEVEL SECURITY;

--
-- Name: subscriptions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.subscriptions ENABLE ROW LEVEL SECURITY;

--
-- Name: tax_calculations; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.tax_calculations ENABLE ROW LEVEL SECURITY;

--
-- Name: api_keys tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.api_keys USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: audit_log tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.audit_log USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: billing_intervals tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.billing_intervals USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: billing_provider_connections tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.billing_provider_connections USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: checkout_sessions tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.checkout_sessions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: credit_note_line_items tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.credit_note_line_items USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: credit_notes tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.credit_notes USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customer_billing_profiles tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customer_billing_profiles USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customer_credit_ledger tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customer_credit_ledger USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customer_portal_magic_links tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customer_portal_magic_links USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customer_portal_sessions tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customer_portal_sessions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customer_price_overrides tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customer_price_overrides USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: customers tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.customers USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: dashboard_sessions tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.dashboard_sessions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: dunning_policies tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.dunning_policies USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: email_outbox tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.email_outbox USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: idempotency_keys tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.idempotency_keys USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_charge_attempts tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_charge_attempts USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_disputes tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_disputes USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_dunning_events tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_dunning_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_dunning_runs tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_dunning_runs USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_line_items tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_line_items USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoice_stripe_refunds tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoice_stripe_refunds USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: invoices tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.invoices USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: member_invitations tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.member_invitations USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR (tenant_id = current_setting('app.tenant_id'::text, true))));


--
-- Name: meters tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.meters USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: payment_methods tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.payment_methods USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: payment_update_tokens tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.payment_update_tokens USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: plan_price_versions tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.plan_price_versions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: plan_prices tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.plan_prices USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: plans tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.plans USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: provider_cost_rates tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.provider_cost_rates USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: recipe_instances tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.recipe_instances USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: stripe_provider_credentials tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.stripe_provider_credentials USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: stripe_webhook_events tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.stripe_webhook_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: subscription_items tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.subscription_items USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: subscriptions tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.subscriptions USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: tax_calculations tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.tax_calculations USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR (tenant_id = current_setting('app.tenant_id'::text, true))));


--
-- Name: tenant_settings tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.tenant_settings USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR (tenant_id = current_setting('app.tenant_id'::text, true))));


--
-- Name: usage_events tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.usage_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: usage_held_events tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.usage_held_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: user_tenants tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.user_tenants USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR (tenant_id = current_setting('app.tenant_id'::text, true))));


--
-- Name: webhook_deliveries tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.webhook_deliveries USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: webhook_endpoints tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.webhook_endpoints USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: webhook_events tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.webhook_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: webhook_outbox tenant_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY tenant_isolation ON public.webhook_outbox USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));


--
-- Name: tenant_settings; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.tenant_settings ENABLE ROW LEVEL SECURITY;

--
-- Name: usage_events; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.usage_events ENABLE ROW LEVEL SECURITY;

--
-- Name: usage_held_events; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.usage_held_events ENABLE ROW LEVEL SECURITY;

--
-- Name: user_tenants; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.user_tenants ENABLE ROW LEVEL SECURITY;

--
-- Name: webhook_deliveries; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.webhook_deliveries ENABLE ROW LEVEL SECURITY;

--
-- Name: webhook_endpoints; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.webhook_endpoints ENABLE ROW LEVEL SECURITY;

--
-- Name: webhook_events; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.webhook_events ENABLE ROW LEVEL SECURITY;

--
-- Name: webhook_outbox; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.webhook_outbox ENABLE ROW LEVEL SECURITY;

--
-- Name: FUNCTION leader_fence(p_role text, p_token bigint); Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON FUNCTION public.leader_fence(p_role text, p_token bigint) TO hardcount_app;


--
-- Name: FUNCTION leader_pause(p_role text, p_by text, p_reason text); Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON FUNCTION public.leader_pause(p_role text, p_by text, p_reason text) TO hardcount_app;


--
-- Name: FUNCTION leader_unpause(p_role text); Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON FUNCTION public.leader_unpause(p_role text) TO hardcount_app;


--
-- Name: TABLE api_keys; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.api_keys TO hardcount_app;


--
-- Name: TABLE audit_log; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,REFERENCES,TRIGGER ON TABLE public.audit_log TO hardcount_app;


--
-- Name: TABLE billing_intervals; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.billing_intervals TO hardcount_app;


--
-- Name: TABLE billing_provider_connections; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.billing_provider_connections TO hardcount_app;


--
-- Name: TABLE credit_note_line_items; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.credit_note_line_items TO hardcount_app;


--
-- Name: TABLE credit_notes; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.credit_notes TO hardcount_app;


--
-- Name: TABLE customer_billing_profiles; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.customer_billing_profiles TO hardcount_app;


--
-- Name: TABLE customer_credit_ledger; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.customer_credit_ledger TO hardcount_app;


--
-- Name: TABLE customer_portal_magic_links; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.customer_portal_magic_links TO hardcount_app;


--
-- Name: TABLE customer_portal_sessions; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.customer_portal_sessions TO hardcount_app;


--
-- Name: TABLE customer_price_overrides; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.customer_price_overrides TO hardcount_app;


--
-- Name: TABLE customers; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.customers TO hardcount_app;


--
-- Name: TABLE dunning_policies; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.dunning_policies TO hardcount_app;


--
-- Name: TABLE idempotency_keys; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.idempotency_keys TO hardcount_app;


--
-- Name: TABLE invoice_charge_attempts; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.invoice_charge_attempts TO hardcount_app;


--
-- Name: TABLE invoice_disputes; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.invoice_disputes TO hardcount_app;


--
-- Name: TABLE invoice_dunning_events; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.invoice_dunning_events TO hardcount_app;


--
-- Name: TABLE invoice_dunning_runs; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.invoice_dunning_runs TO hardcount_app;


--
-- Name: TABLE invoice_line_items; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.invoice_line_items TO hardcount_app;


--
-- Name: TABLE invoice_stripe_refunds; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.invoice_stripe_refunds TO hardcount_app;


--
-- Name: TABLE invoices; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.invoices TO hardcount_app;


--
-- Name: TABLE leader_leases; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.leader_leases TO hardcount_app;


--
-- Name: TABLE leader_status; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT ON TABLE public.leader_status TO hardcount_app;


--
-- Name: TABLE login_throttle; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.login_throttle TO hardcount_app;


--
-- Name: TABLE meters; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.meters TO hardcount_app;


--
-- Name: TABLE payment_methods; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.payment_methods TO hardcount_app;


--
-- Name: TABLE payment_update_tokens; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.payment_update_tokens TO hardcount_app;


--
-- Name: TABLE plan_price_versions; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.plan_price_versions TO hardcount_app;


--
-- Name: TABLE plan_prices; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.plan_prices TO hardcount_app;


--
-- Name: TABLE plans; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.plans TO hardcount_app;


--
-- Name: TABLE recipe_instances; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.recipe_instances TO hardcount_app;


--
-- Name: TABLE restore_catchup; Type: ACL; Schema: public; Owner: -
--

GRANT SELECT ON TABLE public.restore_catchup TO hardcount_app;


--
-- Name: TABLE stripe_provider_credentials; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.stripe_provider_credentials TO hardcount_app;


--
-- Name: TABLE stripe_webhook_events; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.stripe_webhook_events TO hardcount_app;


--
-- Name: TABLE subscription_items; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.subscription_items TO hardcount_app;


--
-- Name: TABLE subscriptions; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.subscriptions TO hardcount_app;


--
-- Name: TABLE tenant_settings; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.tenant_settings TO hardcount_app;


--
-- Name: TABLE tenants; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.tenants TO hardcount_app;


--
-- Name: TABLE usage_events; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.usage_events TO hardcount_app;


--
-- Name: TABLE usage_held_events; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.usage_held_events TO hardcount_app;


--
-- Name: TABLE webhook_deliveries; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.webhook_deliveries TO hardcount_app;


--
-- Name: TABLE webhook_endpoints; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.webhook_endpoints TO hardcount_app;


--
-- Name: TABLE webhook_events; Type: ACL; Schema: public; Owner: -
--

GRANT ALL ON TABLE public.webhook_events TO hardcount_app;


--
-- PostgreSQL database dump complete
--


--
-- Migration 0174's seed, as written.
--

INSERT INTO public.leader_leases (role, holder_token)
SELECT r, (extract(epoch FROM clock_timestamp()) * 1000)::bigint
FROM unnest(ARRAY['billing','dunning','webhook_outbox','email_outbox','webhook_delivery']) AS r;

--
-- Migration 0150's revoke, so installs whose hardcount_app has default
-- privileges end with the same access as the history gives them.
--

REVOKE UPDATE, DELETE, TRUNCATE ON TABLE public.audit_log FROM hardcount_app;

--
-- Migration 00223's revoke and grant, as written, for the same reason.
--

REVOKE ALL ON TABLE public.restore_catchup FROM hardcount_app;
GRANT SELECT ON TABLE public.restore_catchup TO hardcount_app;
