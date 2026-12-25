-- Yabanin consolidated schema baseline (full squash of migrations 0001..0045).
-- Owner decision 2026-12-25: merge all migrations into one clean DDL pair —
-- there are no existing installations, so no upgrade path needs the numbered
-- chain. This file carries the FINAL shape of every object directly: column
-- additions are folded into their CREATE TABLE bodies, and added constraints,
-- indexes, triggers, policies and row-level security appear once, in final
-- form. Every foreign key is declared out of line, after all referenced
-- tables and their primary-key, unique and index definitions exist, so a
-- fresh apply never points at a constraint that does not exist yet. There
-- are no ALTER TABLE ADD/DROP/ALTER COLUMN evolution steps, no
-- expand-contract staging, and no legacy-row backfills (the 0010
-- partial_versions and 0036 dimensional lineage backfills touched only rows a
-- fresh install can never have). All security posture — RLS ENABLE/FORCE,
-- org/region isolation policies, immutability triggers and their guard
-- functions — is carried exactly as the 45-migration chain left it.
-- models_registry ships empty (see its data section); the
-- provider_jurisdictions seeds include the 0005 cloud rows. A fresh database
-- runs this file once; a ledger that already records a version never replays
-- it. The down side drops everything this file creates and discards all data:
-- it is a destructive reset, not a replay of the historical down steps.
SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: vector; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;


--
-- Name: EXTENSION vector; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION vector IS 'vector data type and ivfflat and hnsw access methods';


--
-- Name: block_lineage_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.block_lineage_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'request_lineage is append-only (PB1.2 tamper-evidence)';
END;
$$;


--
-- Name: bump_cache_version_on_model_update(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.bump_cache_version_on_model_update() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- When models_registry.version is bumped, update all cache entries for
    -- that model_tier to the new version, causing semantic lookups with
    -- the old version to miss (invalidating stale cached responses).
    UPDATE cache_entries
    SET model_version = NEW.version::text
    WHERE model_tier = NEW.model_name AND model_version = OLD.version::text;
    RETURN NEW;
END;
$$;


--
-- Name: set_updated_at(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.set_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$;


SET default_tablespace = '';

SET default_table_access_method = heap;

--
--
-- Name: guard_pack_check_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_pack_check_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.revision > 0 AND NEW.revision <> OLD.revision + 1 THEN
        RAISE EXCEPTION 'stale guard pack revision';
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: invalidate_chat_verification(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.invalidate_chat_verification() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT NEW.enabled OR
       (NEW.org_id, NEW.model_name, NEW.provider, NEW.upstream_url,
        NEW.upstream_api_key, NEW.key_version, NEW.region)
       IS DISTINCT FROM
       (OLD.org_id, OLD.model_name, OLD.provider, OLD.upstream_url,
        OLD.upstream_api_key, OLD.key_version, OLD.region) THEN
        NEW.chat_verified_at := NULL;
        IF OLD.chat_verified_at IS NOT NULL AND NEW.key_version = OLD.key_version THEN
            NEW.key_version := OLD.key_version + 1;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: protect_carbon_credit_certificate(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_carbon_credit_certificate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires its certificates.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'carbon-credit certificate records are never deleted';
END;
$$;

--
-- Name: protect_dimensional_method(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_dimensional_method() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires all its accounting records.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'dimensional method versions are immutable';
END;
$$;

--
-- Name: protect_eco_unit(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_eco_unit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires its units.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'eco unit versions are immutable';
END;
$$;

--
-- Name: request_attempt_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.request_attempt_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' AND EXISTS (SELECT FROM public.request_attempt_sets WHERE org_id = NEW.org_id AND invocation_id = NEW.invocation_id AND seal_xid = pg_current_xact_id()) THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'sealed attempt metadata is immutable';
END;
$$;

-- Name: a2a_agents; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.a2a_agents (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    display_name text,
    url text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT a2a_agents_name_check CHECK (((name <> ''::text) AND (name = lower(name)) AND (name ~ '^[a-z0-9][a-z0-9_-]*$'::text))),
    CONSTRAINT a2a_agents_url_https_check CHECK ((url ~~ 'https://%'::text))
);


--
-- Name: ab_assignments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ab_assignments (
    experiment_id uuid NOT NULL,
    org_id uuid NOT NULL,
    variant text NOT NULL,
    assigned_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ab_assignments_variant_check CHECK ((variant = ANY (ARRAY['control'::text, 'treatment'::text])))
);


--
-- Name: ab_experiments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ab_experiments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name text NOT NULL,
    org_id uuid NOT NULL,
    control_variant text DEFAULT 'control'::text NOT NULL,
    treatment_variant text DEFAULT 'treatment'::text NOT NULL,
    traffic_pct integer DEFAULT 50 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    experiment_type text DEFAULT 'cache'::text,
    CONSTRAINT ab_experiments_experiment_type_check CHECK ((experiment_type = ANY (ARRAY['cache'::text, 'classifier'::text]))),
    CONSTRAINT ab_experiments_traffic_pct_check CHECK (((traffic_pct >= 0) AND (traffic_pct <= 100)))
);


--
-- Name: admin_audit_logs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.admin_audit_logs (
    id text NOT NULL,
    action text NOT NULL,
    resource text DEFAULT ''::text NOT NULL,
    details text DEFAULT '{}'::text NOT NULL,
    admin_id text DEFAULT ''::text NOT NULL,
    admin_name text DEFAULT ''::text NOT NULL,
    ip_address text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    prev_hash text,
    row_hash text DEFAULT ''::text NOT NULL,
    seq bigint NOT NULL,
    hash_version smallint DEFAULT 1 NOT NULL,
    before_snapshot text,
    after_snapshot text,
    reason text DEFAULT ''::text NOT NULL
);


--
-- Name: admin_audit_logs_seq_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.admin_audit_logs_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: admin_audit_logs_seq_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.admin_audit_logs_seq_seq OWNED BY public.admin_audit_logs.seq;


--
-- Name: admin_audit_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.admin_audit_outbox (
    id text NOT NULL,
    payload jsonb NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: admin_org_memberships; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.admin_org_memberships (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    org_id uuid NOT NULL,
    role text DEFAULT 'reader'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: admin_users; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.admin_users (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    email text NOT NULL,
    password_hash text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    is_root boolean DEFAULT false NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    global_role text,
    sessions_changed_at timestamp with time zone,
    CONSTRAINT chk_admin_users_global_role CHECK (((global_role IS NULL) OR (global_role = 'security_auditor'::text)))
);


--
-- Name: agent_budgets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.agent_budgets (
    agent_id uuid NOT NULL,
    daily_limit_cents bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: agent_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.agent_keys (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    key_hash text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    parent_id uuid,
    expires_at timestamp with time zone,
    daily_limit_cents bigint
);


--
-- Name: agent_profiles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.agent_profiles (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    tier_hint text DEFAULT ''::text NOT NULL,
    mcp_grants jsonb DEFAULT '[]'::jsonb NOT NULL,
    budget_cap_cents bigint,
    guard_mode text DEFAULT 'standard'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: agent_spend_daily; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.agent_spend_daily (
    agent_id uuid NOT NULL,
    day date NOT NULL,
    cost_cents bigint DEFAULT 0 NOT NULL,
    tokens_in bigint DEFAULT 0 NOT NULL,
    tokens_out bigint DEFAULT 0 NOT NULL,
    cost_micro_usd bigint DEFAULT 0 NOT NULL,
    reserved_micro_usd bigint DEFAULT 0 NOT NULL,
    CONSTRAINT agent_spend_daily_reserved_micro_usd_check CHECK ((reserved_micro_usd >= 0))
);


--
-- Name: analytics_rollup_hourly; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.analytics_rollup_hourly (
    home_region text DEFAULT current_setting('app.region'::text, true) NOT NULL,
    org_id uuid NOT NULL,
    hour timestamp with time zone NOT NULL,
    model_used text NOT NULL,
    endpoint text NOT NULL,
    team_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    status_class text NOT NULL,
    cache_type text NOT NULL,
    requests bigint DEFAULT 0 NOT NULL,
    tokens_in bigint DEFAULT 0 NOT NULL,
    tokens_out bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cost_usd numeric(18,6) DEFAULT 0 NOT NULL,
    unpriced_requests bigint DEFAULT 0 NOT NULL,
    legacy_rows bigint DEFAULT 0 NOT NULL,
    errors bigint DEFAULT 0 NOT NULL,
    retried_requests bigint DEFAULT 0 NOT NULL,
    fallback_requests bigint DEFAULT 0 NOT NULL,
    cache_hits bigint DEFAULT 0 NOT NULL
);

ALTER TABLE ONLY public.analytics_rollup_hourly FORCE ROW LEVEL SECURITY;


--
-- Name: analytics_views; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.analytics_views (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    owner_id text NOT NULL,
    name text NOT NULL,
    query jsonb NOT NULL,
    shared boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: api_key_model_whitelist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.api_key_model_whitelist (
    id bigint NOT NULL,
    api_key_id uuid NOT NULL,
    model_name text NOT NULL,
    allowed boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: api_key_model_whitelist_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.api_key_model_whitelist_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: api_key_model_whitelist_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.api_key_model_whitelist_id_seq OWNED BY public.api_key_model_whitelist.id;


--
-- Name: api_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.api_keys (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    key_hash text NOT NULL,
    org_id uuid,
    name text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    team_id uuid NOT NULL,
    user_id uuid,
    expires_at timestamp with time zone,
    labels jsonb DEFAULT '{}'::jsonb NOT NULL,
    labels_locked boolean DEFAULT false NOT NULL,
    can_mint_sessions boolean DEFAULT false NOT NULL,
    can_read_usage boolean DEFAULT false NOT NULL,
    last_used_at timestamp with time zone,
    priority smallint DEFAULT 5 NOT NULL,
    CONSTRAINT api_keys_priority_check CHECK (((priority >= 0) AND (priority <= 9)))
);


--
-- Name: budget_allowances; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.budget_allowances (
    id bigint NOT NULL,
    replica_id text NOT NULL,
    scope_kind text NOT NULL,
    scope_key text NOT NULL,
    period text DEFAULT ''::text NOT NULL,
    org_id text NOT NULL,
    granted_micro_usd bigint DEFAULT 0 NOT NULL,
    returned_micro_usd bigint DEFAULT 0 NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    lease_until timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT budget_allowances_granted_micro_usd_check CHECK ((granted_micro_usd >= 0)),
    CONSTRAINT budget_allowances_returned_micro_usd_check CHECK ((returned_micro_usd >= 0)),
    CONSTRAINT budget_allowances_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['wallet'::text, 'team_month'::text, 'agent_day'::text, 'session'::text]))),
    CONSTRAINT budget_allowances_status_check CHECK ((status = ANY (ARRAY['active'::text, 'expired'::text, 'draining'::text, 'released'::text])))
);


--
-- Name: budget_allowances_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.budget_allowances ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.budget_allowances_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: cache_entries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cache_entries (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    model_tier text NOT NULL,
    prompt_hash text NOT NULL,
    embedding public.vector(384) NOT NULL,
    response jsonb NOT NULL,
    sse_chunks jsonb,
    tokens_in integer DEFAULT 0 NOT NULL,
    tokens_out integer DEFAULT 0 NOT NULL,
    hit_count integer DEFAULT 0 NOT NULL,
    model_version text DEFAULT '1'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone DEFAULT (now() + '24:00:00'::interval) NOT NULL
);


--
-- Name: carbon_factors; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.carbon_factors (
    id uuid NOT NULL,
    model_name text NOT NULL,
    provider text DEFAULT ''::text NOT NULL,
    gco2e_per_1m numeric(10,4) DEFAULT 0 NOT NULL,
    unit text DEFAULT 'tokens'::text NOT NULL,
    source text DEFAULT ''::text NOT NULL,
    verified boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: classifier_ab_assignments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.classifier_ab_assignments (
    id bigint NOT NULL,
    experiment_id uuid NOT NULL,
    org_id text NOT NULL,
    variant text NOT NULL,
    assigned_at timestamp with time zone DEFAULT now(),
    CONSTRAINT classifier_ab_assignments_variant_check CHECK ((variant = ANY (ARRAY['control'::text, 'treatment'::text])))
);


--
-- Name: classifier_ab_assignments_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.classifier_ab_assignments_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: classifier_ab_assignments_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.classifier_ab_assignments_id_seq OWNED BY public.classifier_ab_assignments.id;


--
-- Name: classifier_cache; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.classifier_cache (
    id bigint NOT NULL,
    org_id text NOT NULL,
    prompt_hash text NOT NULL,
    embedding public.vector(384),
    class text NOT NULL,
    confidence double precision NOT NULL,
    source text NOT NULL,
    hit_count integer DEFAULT 0,
    created_at timestamp with time zone DEFAULT now(),
    expires_at timestamp with time zone DEFAULT (now() + '7 days'::interval)
);


--
-- Name: classifier_cache_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.classifier_cache_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: classifier_cache_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.classifier_cache_id_seq OWNED BY public.classifier_cache.id;


--
-- Name: classifier_feedback; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.classifier_feedback (
    id bigint NOT NULL,
    org_id text NOT NULL,
    request_id text NOT NULL,
    prompt_hash text NOT NULL,
    original_class text NOT NULL,
    action text NOT NULL,
    created_at timestamp with time zone DEFAULT now(),
    CONSTRAINT classifier_feedback_action_check CHECK ((action = ANY (ARRAY['thumbs_up'::text, 'thumbs_down'::text, 'regenerate'::text]))),
    CONSTRAINT classifier_feedback_original_class_check CHECK ((original_class = ANY (ARRAY['easy'::text, 'medium'::text, 'hard'::text])))
);


--
-- Name: classifier_feedback_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.classifier_feedback_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: classifier_feedback_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.classifier_feedback_id_seq OWNED BY public.classifier_feedback.id;


--
-- Name: compliance_reports; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.compliance_reports (
    id uuid NOT NULL,
    org_id text NOT NULL,
    vertical text NOT NULL,
    from_date date NOT NULL,
    until_date date NOT NULL,
    report_body jsonb NOT NULL,
    sha256_hash text NOT NULL,
    hmac_sig text NOT NULL,
    generated_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    CONSTRAINT compliance_reports_vertical_check CHECK ((vertical = ANY (ARRAY['halal'::text, 'carbon'::text, 'healthcare'::text, 'finance'::text, 'defense'::text, 'education'::text, 'legal'::text, 'retail'::text])))
);


--
-- Name: credit_transactions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.credit_transactions (
    id bigint NOT NULL,
    org_id text NOT NULL,
    amount_cents bigint NOT NULL,
    balance_after bigint NOT NULL,
    type text NOT NULL,
    request_id text,
    invoice_ref text,
    metadata jsonb DEFAULT '{}'::jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    amount_micro_usd bigint,
    invocation_id uuid,
    CONSTRAINT credit_transactions_type_check CHECK ((type = ANY (ARRAY['topup'::text, 'usage'::text])))
);


--
-- Name: credit_transactions_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.credit_transactions_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: credit_transactions_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.credit_transactions_id_seq OWNED BY public.credit_transactions.id;


--
-- Name: developer_users; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.developer_users (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    email text NOT NULL,
    oidc_subject text,
    display_name text DEFAULT ''::text NOT NULL,
    org_id uuid NOT NULL,
    team_id uuid NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: evalgate_results; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.evalgate_results (
    id bigint NOT NULL,
    org_id text NOT NULL,
    request_id text NOT NULL,
    prompt text NOT NULL,
    cheap_model text NOT NULL,
    premium_model text NOT NULL,
    cheap_quality double precision NOT NULL,
    premium_quality double precision NOT NULL,
    should_upgrade boolean DEFAULT false NOT NULL,
    reason text,
    created_at timestamp with time zone DEFAULT now(),
    raw_confidence double precision
);


--
-- Name: evalgate_results_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.evalgate_results_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: evalgate_results_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.evalgate_results_id_seq OWNED BY public.evalgate_results.id;


--
-- Name: event_inbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.event_inbox (
    id bigint NOT NULL,
    source text NOT NULL,
    consumer text NOT NULL,
    event_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: event_inbox_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.event_inbox ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.event_inbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: jit_access; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.jit_access (
    id uuid NOT NULL,
    admin_id text NOT NULL,
    requested_role text NOT NULL,
    reason text NOT NULL,
    approver_id text,
    status text DEFAULT 'pending'::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: key_rate_limits; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.key_rate_limits (
    scope text NOT NULL,
    subject_id text NOT NULL,
    rpm bigint,
    tpm bigint,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT key_rate_limits_has_limit CHECK (((rpm IS NOT NULL) OR (tpm IS NOT NULL))),
    CONSTRAINT key_rate_limits_scope CHECK ((scope = ANY (ARRAY['key'::text, 'team'::text, 'org'::text]))),
    CONSTRAINT key_rate_limits_values CHECK ((((rpm IS NULL) OR (rpm >= 1)) AND ((tpm IS NULL) OR (tpm >= 1))))
);


--
-- Name: label_policies; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.label_policies (
    org_id uuid NOT NULL,
    policy jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL
);


--
-- Name: label_rollup_hourly; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.label_rollup_hourly (
    home_region text DEFAULT current_setting('app.region'::text, true) NOT NULL,
    org_id uuid NOT NULL,
    hour timestamp with time zone NOT NULL,
    key text NOT NULL,
    value text NOT NULL,
    requests bigint DEFAULT 0 NOT NULL,
    tokens_in bigint DEFAULT 0 NOT NULL,
    tokens_out bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cost_usd numeric(18,6) DEFAULT 0 NOT NULL,
    unpriced_requests bigint DEFAULT 0 NOT NULL,
    legacy_rows bigint DEFAULT 0 NOT NULL,
    errors bigint DEFAULT 0 NOT NULL,
    retried_requests bigint DEFAULT 0 NOT NULL,
    fallback_requests bigint DEFAULT 0 NOT NULL,
    cache_hits bigint DEFAULT 0 NOT NULL
);

ALTER TABLE ONLY public.label_rollup_hourly FORCE ROW LEVEL SECURITY;


--
-- Name: license_activation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.license_activation (
    id integer DEFAULT 1 NOT NULL,
    license_token text NOT NULL,
    org_id text NOT NULL,
    seats integer DEFAULT 1 NOT NULL,
    features text[] DEFAULT '{}'::text[] NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    issued_at timestamp with time zone NOT NULL,
    activated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_checked_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT license_activation_id_check CHECK ((id = 1))
);


--
-- Name: lineage_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.lineage_outbox (
    id bigint NOT NULL,
    request_id text NOT NULL,
    org_id uuid NOT NULL,
    model_used text NOT NULL,
    inference_region text,
    model_origin_country text,
    log_storage_region text,
    provider_entity_jurisdiction text,
    region_evidence text,
    attestation_hash text NOT NULL,
    attestation_signature text,
    attestation_key_id text,
    raw_attestation jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    relayed_at timestamp with time zone
);


--
-- Name: lineage_outbox_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.lineage_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: lineage_outbox_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.lineage_outbox_id_seq OWNED BY public.lineage_outbox.id;


--
-- Name: log_export_watermark; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.log_export_watermark (
    id integer DEFAULT 1 NOT NULL,
    last_id bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT log_export_watermark_singleton CHECK ((id = 1))
);


--
-- Name: marketplace_listings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.marketplace_listings (
    id uuid NOT NULL,
    plugin_id text NOT NULL,
    org_id text NOT NULL,
    tier text DEFAULT 'free'::text NOT NULL,
    installed_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: mcp_server_credentials; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_server_credentials (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    server_id uuid NOT NULL,
    kind text NOT NULL,
    secret_ct text NOT NULL,
    secret_last4 text DEFAULT ''::text NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT mcp_server_credentials_kind_check CHECK ((kind = ANY (ARRAY['headers'::text, 'oauth'::text]))),
    CONSTRAINT mcp_server_credentials_secret_ct_check CHECK ((secret_ct <> ''::text)),
    CONSTRAINT mcp_server_credentials_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.mcp_server_credentials FORCE ROW LEVEL SECURITY;


--
-- Name: mcp_server_grants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_server_grants (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    server_name text NOT NULL,
    allowed_tools jsonb DEFAULT '[]'::jsonb NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    allowed_actions jsonb DEFAULT '["invoke","list"]'::jsonb NOT NULL,
    CONSTRAINT mcp_server_grants_name_check CHECK (((server_name <> ''::text) AND (server_name = lower(server_name)) AND (server_name ~ '^[a-z0-9][a-z0-9_-]*$'::text))),
    CONSTRAINT mcp_server_grants_tools_array_check CHECK ((jsonb_typeof(allowed_tools) = 'array'::text))
);


--
-- Name: mcp_servers; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_servers (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    display_name text,
    url text NOT NULL,
    transport text DEFAULT 'http-sse'::text NOT NULL,
    allowed_tools jsonb DEFAULT '[]'::jsonb NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    credential_mode text DEFAULT 'auto'::text NOT NULL,
    config_version bigint DEFAULT 1::bigint NOT NULL,
    CONSTRAINT mcp_servers_allowed_tools_array_check CHECK ((jsonb_typeof(allowed_tools) = 'array'::text)),
    CONSTRAINT mcp_servers_name_check CHECK (((name <> ''::text) AND (name = lower(name)) AND (name ~ '^[a-z0-9][a-z0-9_-]*$'::text))),
    CONSTRAINT mcp_servers_transport_check CHECK ((transport = 'http-sse'::text)),
    CONSTRAINT mcp_servers_url_https_check CHECK ((url ~~ 'https://%'::text))
);


--
-- Name: mcp_user_credentials; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_user_credentials (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    server_id uuid NOT NULL,
    agent_key_id uuid NOT NULL,
    kind text NOT NULL,
    secret_ct text NOT NULL,
    secret_last4 text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    flow_state text DEFAULT ''::text NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    expires_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    code_verifier_ct text,
    CONSTRAINT mcp_user_credentials_kind_check CHECK ((kind = ANY (ARRAY['headers'::text, 'oauth'::text]))),
    CONSTRAINT mcp_user_credentials_secret_ct_check CHECK ((secret_ct <> ''::text)),
    CONSTRAINT mcp_user_credentials_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'active'::text, 'orphaned'::text, 'needs_reauth'::text, 'needs_update'::text]))),
    CONSTRAINT mcp_user_credentials_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.mcp_user_credentials FORCE ROW LEVEL SECURITY;


--
-- Name: member_invites; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.member_invites (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    email text NOT NULL,
    role text DEFAULT 'reader'::text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    accepted_at timestamp with time zone,
    created_by uuid NOT NULL,
    invited_user_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT member_invites_email_check CHECK ((email <> ''::text)),
    CONSTRAINT member_invites_role_check CHECK ((role <> ''::text)),
    CONSTRAINT member_invites_token_hash_check CHECK ((token_hash <> ''::text))
);

ALTER TABLE ONLY public.member_invites FORCE ROW LEVEL SECURITY;


--
-- Name: messages; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.messages (
    id bigint NOT NULL,
    session_id uuid NOT NULL,
    role text NOT NULL,
    content text NOT NULL,
    tokens_used integer DEFAULT 0 NOT NULL,
    routing_meta jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    home_region text DEFAULT current_setting('app.region'::text, true) NOT NULL
);

ALTER TABLE ONLY public.messages FORCE ROW LEVEL SECURITY;


--
-- Name: messages_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.messages_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: messages_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.messages_id_seq OWNED BY public.messages.id;


--
-- Name: model_aliases; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.model_aliases (
    alias text NOT NULL,
    target_model text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT chk_model_aliases_alias CHECK ((alias ~ '^[A-Za-z0-9._:/@-]{1,128}\*?$'::text))
);


--
-- Name: models_pricing; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.models_pricing (
    id bigint NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    input_per_m numeric(10,6) NOT NULL,
    output_per_m numeric(10,6) NOT NULL,
    cache_write_per_m numeric(10,6) DEFAULT 0,
    cache_read_per_m numeric(10,6) DEFAULT 0,
    effective_from timestamp with time zone DEFAULT now() NOT NULL,
    effective_to timestamp with time zone,
    source text DEFAULT 'manual'::text NOT NULL,
    source_ref text,
    updated_by text,
    CONSTRAINT chk_models_pricing_source CHECK ((source = ANY (ARRAY['manual'::text, 'catalog'::text, 'local_gpu'::text, 'seed'::text])))
);


--
-- Name: models_pricing_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.models_pricing_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: models_pricing_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.models_pricing_id_seq OWNED BY public.models_pricing.id;


--
-- Name: models_registry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.models_registry (
    id integer NOT NULL,
    model_name text NOT NULL,
    display_name text NOT NULL,
    tier text DEFAULT 'smart'::text NOT NULL,
    upstream_url text,
    upstream_api_key text,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider text DEFAULT 'openai-compat'::text NOT NULL,
    fallback_model text,
    failover_models text[] DEFAULT '{}'::text[] NOT NULL,
    tier_pool text[] DEFAULT '{}'::text[] NOT NULL,
    upstream_timeout_ms integer,
    version integer DEFAULT 1 NOT NULL,
    weight integer DEFAULT 1 NOT NULL,
    region text DEFAULT 'GLOBAL'::text NOT NULL,
    model_origin_country text DEFAULT ''::text NOT NULL,
    country text,
    jurisdiction text,
    sovereignty_tier text DEFAULT 'foreign'::text NOT NULL,
    vendor_hq text,
    weights_url text,
    cn_flagged boolean DEFAULT false NOT NULL,
    CONSTRAINT chk_provider CHECK ((provider = ANY (ARRAY['openai'::text, 'openai-compat'::text, 'anthropic'::text, 'custom'::text, 'vllm'::text, 'ollama'::text, 'tgi'::text, 'sakana'::text, 'sarvam'::text, 'krutrim'::text, 'naver'::text, 'falcon'::text, 'jais'::text, 'mistral'::text, 'yandex'::text, 'sber'::text, 'llamacpp'::text, 'zai-coding'::text, 'azure-openai'::text]))),
    CONSTRAINT chk_sovereignty_tier CHECK ((sovereignty_tier = ANY (ARRAY['full'::text, 'partial'::text, 'open_weights'::text, 'foreign'::text])))
);


--
-- Name: models_registry_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.models_registry_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: models_registry_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.models_registry_id_seq OWNED BY public.models_registry.id;


--
-- Name: org_caps; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_caps (
    org_id uuid NOT NULL,
    rpm bigint,
    tpm bigint,
    monthly_budget_cents bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    input_tokens_per_min bigint,
    output_tokens_per_min bigint,
    key_tokens_per_min bigint,
    CONSTRAINT org_caps_input_tokens_per_min_check CHECK (((input_tokens_per_min IS NULL) OR (input_tokens_per_min >= 1))),
    CONSTRAINT org_caps_key_tokens_per_min_check CHECK (((key_tokens_per_min IS NULL) OR (key_tokens_per_min >= 1))),
    CONSTRAINT org_caps_monthly_budget_cents_check CHECK (((monthly_budget_cents IS NULL) OR (monthly_budget_cents >= 1))),
    CONSTRAINT org_caps_output_tokens_per_min_check CHECK (((output_tokens_per_min IS NULL) OR (output_tokens_per_min >= 1))),
    CONSTRAINT org_caps_rpm_check CHECK (((rpm IS NULL) OR (rpm >= 1))),
    CONSTRAINT org_caps_tpm_check CHECK (((tpm IS NULL) OR (tpm >= 1)))
);


--
-- Name: org_credits; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_credits (
    org_id text NOT NULL,
    balance_cents bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    remainder_micro_usd bigint DEFAULT 0 NOT NULL,
    reserved_micro_usd bigint DEFAULT 0 NOT NULL,
    grace_floor_cents bigint,
    CONSTRAINT org_credits_grace_floor_cents_check CHECK (((grace_floor_cents >= '-100000'::integer) AND (grace_floor_cents <= 0))),
    CONSTRAINT org_credits_remainder_micro_usd_check CHECK (((remainder_micro_usd >= 0) AND (remainder_micro_usd < 10000))),
    CONSTRAINT org_credits_reserved_micro_usd_check CHECK ((reserved_micro_usd >= 0))
);


--
-- Name: org_custom_models; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_custom_models (
    id bigint NOT NULL,
    org_id uuid NOT NULL,
    model_name text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    tier text DEFAULT 'smart'::text NOT NULL,
    upstream_url text,
    upstream_api_key text,
    key_last4 text DEFAULT ''::text NOT NULL,
    provider text DEFAULT 'openai-compat'::text NOT NULL,
    upstream_timeout_ms integer,
    region text DEFAULT 'GLOBAL'::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    key_version integer DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    chat_verified_at timestamptz,
    CONSTRAINT org_custom_models_key_version_check CHECK ((key_version >= 1)),
    CONSTRAINT org_custom_models_model_name_check CHECK ((model_name <> ''::text)),
    CONSTRAINT org_custom_models_provider_check CHECK ((provider <> ''::text))
);

ALTER TABLE ONLY public.org_custom_models FORCE ROW LEVEL SECURITY;


--
-- Name: org_custom_models_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.org_custom_models ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.org_custom_models_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: org_home_region; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_home_region (
    org_id text NOT NULL,
    home_region text NOT NULL,
    residency_pinned boolean DEFAULT true NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: org_lineage_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_lineage_keys (
    key_id text NOT NULL,
    org_id text NOT NULL,
    version integer NOT NULL,
    public_key bytea NOT NULL,
    private_key text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone
);


--
-- Name: org_onboarding; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_onboarding (
    org_id uuid NOT NULL,
    completed boolean DEFAULT false NOT NULL,
    skipped boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_onboarding_state_check CHECK ((NOT (completed AND skipped)))
);

ALTER TABLE ONLY public.org_onboarding FORCE ROW LEVEL SECURITY;


--
-- Name: org_provider_credentials; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_provider_credentials (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    provider text NOT NULL,
    base_url text DEFAULT ''::text NOT NULL,
    api_key_ct text NOT NULL,
    key_last4 text DEFAULT ''::text NOT NULL,
    key_version integer DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_provider_credentials_key_version_check CHECK ((key_version >= 1)),
    CONSTRAINT org_provider_credentials_name_check CHECK ((name <> ''::text)),
    CONSTRAINT org_provider_credentials_provider_check CHECK ((provider <> ''::text))
);

ALTER TABLE ONLY public.org_provider_credentials FORCE ROW LEVEL SECURITY;


--
-- Name: org_sovereignty_policy; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_sovereignty_policy (
    org_id text NOT NULL,
    required_tier text DEFAULT 'foreign'::text NOT NULL,
    excluded_countries text[] DEFAULT '{}'::text[] NOT NULL,
    buyer_jurisdiction text DEFAULT ''::text NOT NULL,
    cn_allowed boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: org_verticals; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_verticals (
    id uuid NOT NULL,
    org_id text NOT NULL,
    vertical text NOT NULL,
    config_json jsonb DEFAULT '{}'::jsonb NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_verticals_vertical_check CHECK ((vertical = ANY (ARRAY['halal'::text, 'carbon'::text, 'healthcare'::text, 'finance'::text, 'defense'::text, 'education'::text, 'legal'::text, 'retail'::text])))
);


--
-- Name: organizations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.organizations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name text NOT NULL,
    slug text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    cache_mode text DEFAULT 'semantic'::text NOT NULL,
    cache_enabled boolean DEFAULT true NOT NULL,
    routing_mode character varying(20) DEFAULT 'auto'::character varying NOT NULL,
    routing_threshold_confidence double precision DEFAULT 0.6 NOT NULL,
    spend_alert_threshold_usd numeric(12,2),
    spend_alert_webhook_url text,
    last_alert_at timestamp with time zone,
    residency_region text,
    currency text DEFAULT 'USD'::text NOT NULL,
    timezone text DEFAULT 'UTC'::text NOT NULL,
    issue_url_template text,
    reservations_mode text DEFAULT 'off'::text NOT NULL,
    default_output_cap_tokens integer,
    retain_original_text boolean,
    CONSTRAINT organizations_cache_mode_check CHECK ((cache_mode = ANY (ARRAY['off'::text, 'exact'::text, 'semantic'::text]))),
    CONSTRAINT organizations_default_output_cap_tokens_check CHECK ((default_output_cap_tokens > 0)),
    CONSTRAINT organizations_reservations_mode_check CHECK ((reservations_mode = ANY (ARRAY['off'::text, 'shadow'::text, 'enforce'::text])))
);


--
-- Name: organizations_teams; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.organizations_teams (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    slug text NOT NULL,
    parent_team_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: partials; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.partials (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    body text NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT partials_body_check CHECK ((body <> ''::text)),
    CONSTRAINT partials_name_check CHECK ((name <> ''::text)),
    CONSTRAINT partials_name_len_check CHECK ((char_length(name) <= 256)),
    CONSTRAINT partials_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.partials FORCE ROW LEVEL SECURITY;


--
-- Name: partner_api_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.partner_api_keys (
    id uuid NOT NULL,
    org_id text NOT NULL,
    key_hash text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    scopes text[] DEFAULT ARRAY['read'::text],
    rate_limit integer DEFAULT 100 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used timestamp with time zone
);


--
-- Name: plugins_registry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.plugins_registry (
    id text NOT NULL,
    version text DEFAULT '0.0.0'::text NOT NULL,
    kind text NOT NULL,
    vendor text DEFAULT ''::text NOT NULL,
    endpoint text DEFAULT ''::text NOT NULL,
    config jsonb,
    enabled boolean DEFAULT true NOT NULL,
    health text,
    last_checked timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT plugins_registry_kind_check CHECK ((kind = ANY (ARRAY['policy_pack'::text, 'analytics_exporter'::text, 'model_adapter'::text])))
);


--
-- Name: policy_attachments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_attachments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    policy_id uuid NOT NULL,
    org_id uuid NOT NULL,
    key_label text,
    model_pattern text NOT NULL,
    endpoint text NOT NULL,
    priority integer DEFAULT 100 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT policy_attachments_endpoint_check CHECK ((endpoint <> ''::text)),
    CONSTRAINT policy_attachments_model_pattern_check CHECK ((model_pattern <> ''::text)),
    CONSTRAINT policy_attachments_priority_check CHECK ((priority >= 0))
);

ALTER TABLE ONLY public.policy_attachments FORCE ROW LEVEL SECURITY;


--
-- Name: policy_decisions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_decisions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    request_id text DEFAULT ''::text NOT NULL,
    policy_id text NOT NULL,
    policy_version integer DEFAULT 0 NOT NULL,
    mode text NOT NULL,
    verdict text NOT NULL,
    findings jsonb DEFAULT '[]'::jsonb NOT NULL,
    duration_ms bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    invocation_id text NOT NULL DEFAULT '',
    CONSTRAINT policy_decisions_duration_check CHECK ((duration_ms >= 0)),
    CONSTRAINT policy_decisions_mode_check CHECK ((mode = ANY (ARRAY['shadow'::text, 'enforce'::text]))),
    CONSTRAINT policy_decisions_policy_id_check CHECK ((policy_id <> ''::text)),
    CONSTRAINT policy_decisions_policy_version_check CHECK ((policy_version >= 0)),
    CONSTRAINT policy_decisions_verdict_check CHECK ((verdict <> ''::text))
);

ALTER TABLE ONLY public.policy_decisions FORCE ROW LEVEL SECURITY;


--
-- Name: policy_packs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_packs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid,
    region text NOT NULL,
    pack_id text NOT NULL,
    config jsonb DEFAULT '{}'::jsonb NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: policy_pipelines; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_pipelines (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    current_version integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT policy_pipelines_current_version_check CHECK ((current_version >= 1)),
    CONSTRAINT policy_pipelines_name_check CHECK ((name <> ''::text))
);

ALTER TABLE ONLY public.policy_pipelines FORCE ROW LEVEL SECURITY;


--
-- Name: policy_templates; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_templates (
    id text NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    region text NOT NULL,
    pack_id text NOT NULL,
    rules jsonb NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    tags text[] DEFAULT ARRAY[]::text[],
    visible boolean DEFAULT true NOT NULL
);


--
-- Name: policy_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    policy_id uuid NOT NULL,
    org_id uuid NOT NULL,
    version integer NOT NULL,
    yaml text NOT NULL,
    git_sha text DEFAULT ''::text NOT NULL,
    label text DEFAULT 'draft'::text NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT policy_versions_label_check CHECK ((label = ANY (ARRAY['draft'::text, 'active'::text, 'canary'::text]))),
    CONSTRAINT policy_versions_version_check CHECK ((version >= 1)),
    CONSTRAINT policy_versions_yaml_check CHECK ((yaml <> ''::text))
);

ALTER TABLE ONLY public.policy_versions FORCE ROW LEVEL SECURITY;


--
-- Name: prompt_labels; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.prompt_labels (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    prompt_id uuid NOT NULL,
    org_id uuid NOT NULL,
    label text NOT NULL,
    version integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT prompt_labels_label_check CHECK ((label = ANY (ARRAY['draft'::text, 'active'::text, 'canary'::text, 'custom'::text]))),
    CONSTRAINT prompt_labels_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.prompt_labels FORCE ROW LEVEL SECURITY;


--
-- Name: prompt_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.prompt_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    prompt_id uuid NOT NULL,
    org_id uuid NOT NULL,
    version integer NOT NULL,
    template text NOT NULL,
    params jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT prompt_versions_params_check CHECK ((jsonb_typeof(params) = 'object'::text)),
    CONSTRAINT prompt_versions_template_check CHECK ((template <> ''::text)),
    CONSTRAINT prompt_versions_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.prompt_versions FORCE ROW LEVEL SECURITY;


--
-- Name: prompts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.prompts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT prompts_description_len_check CHECK ((char_length(description) <= 1024)),
    CONSTRAINT prompts_name_check CHECK ((name <> ''::text)),
    CONSTRAINT prompts_name_len_check CHECK ((char_length(name) <= 256))
);

ALTER TABLE ONLY public.prompts FORCE ROW LEVEL SECURITY;


--
-- Name: provider_jurisdictions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_jurisdictions (
    provider text NOT NULL,
    corp_country text NOT NULL,
    default_inference_region text NOT NULL,
    data_center_regions text[] DEFAULT '{}'::text[] NOT NULL,
    notes text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: region_daily_rollup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.region_daily_rollup (
    region text NOT NULL,
    day date NOT NULL,
    model_used text NOT NULL,
    request_count bigint DEFAULT 0 NOT NULL,
    total_cost_usd numeric(14,6) DEFAULT 0 NOT NULL,
    total_tokens_in bigint DEFAULT 0 NOT NULL,
    total_tokens_out bigint DEFAULT 0 NOT NULL,
    org_hash_prefix text DEFAULT ''::text NOT NULL
);


--
-- Name: region_rollup_ingest; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.region_rollup_ingest (
    source_region text NOT NULL,
    region text NOT NULL,
    day date NOT NULL,
    model_used text NOT NULL,
    request_count bigint NOT NULL,
    total_cost_usd numeric(14,6) NOT NULL,
    total_tokens_in bigint NOT NULL,
    total_tokens_out bigint NOT NULL,
    org_hash_prefix text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: request_lineage; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_lineage (
    id bigint NOT NULL,
    request_id text NOT NULL,
    org_id text NOT NULL,
    ts timestamp with time zone DEFAULT now() NOT NULL,
    model_used text NOT NULL,
    inference_region text NOT NULL,
    model_origin_country text NOT NULL,
    log_storage_region text NOT NULL,
    provider_entity_jurisdiction text NOT NULL,
    attestation_hash text NOT NULL,
    attestation_signature text,
    attestation_key_id text,
    raw_attestation jsonb NOT NULL,
    model_sovereignty_tier text,
    model_vendor_hq text,
    region_evidence text DEFAULT ''::text NOT NULL,
    record_hash text DEFAULT ''::text NOT NULL,
    prev_hash text
);


--
-- Name: request_lineage_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.request_lineage_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: request_lineage_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.request_lineage_id_seq OWNED BY public.request_lineage.id;


--
-- Name: request_logs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_logs (
    id bigint NOT NULL,
    session_id uuid,
    org_id uuid,
    model_requested text NOT NULL,
    model_used text NOT NULL,
    upstream_url text,
    method text DEFAULT 'POST'::text NOT NULL,
    status_code integer NOT NULL,
    duration_ms integer NOT NULL,
    tokens_in integer DEFAULT 0 NOT NULL,
    tokens_out integer DEFAULT 0 NOT NULL,
    error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    request_id text,
    prompt_hash text,
    response jsonb,
    cache_hit_type text,
    cache_similarity real,
    counterfactual_cost_usd numeric(12,6) DEFAULT 0,
    cost_in_usd numeric(12,6) DEFAULT 0,
    classifier_class text,
    classifier_confidence real,
    classifier_source text,
    tier_used text,
    ab_group text,
    evalgate_sampled boolean DEFAULT false,
    team_id uuid,
    home_region text DEFAULT current_setting('app.region'::text, true) NOT NULL,
    task_id text,
    agent_id uuid,
    routing_decision text,
    upstream_request jsonb,
    upstream_response jsonb,
    first_token_ms integer,
    attempt_count integer DEFAULT 1,
    retry_count integer DEFAULT 0,
    endpoint text DEFAULT 'chat.completions'::text NOT NULL,
    usage_source text DEFAULT 'provider'::text NOT NULL,
    cost_status text DEFAULT 'legacy'::text NOT NULL,
    cache_read_tokens integer,
    cache_creation_tokens integer,
    labels jsonb DEFAULT '{}'::jsonb NOT NULL,
    user_id uuid,
    api_key_id uuid,
    session_key_id uuid,
    invocation_id uuid,
    CONSTRAINT chk_request_logs_cost_status CHECK ((cost_status = ANY (ARRAY['priced'::text, 'unknown_price'::text, 'no_usage'::text, 'cache_hit'::text, 'legacy'::text]))),
    CONSTRAINT chk_request_logs_usage_source CHECK ((usage_source = ANY (ARRAY['provider'::text, 'estimated'::text, 'none'::text])))
);

ALTER TABLE ONLY public.request_logs FORCE ROW LEVEL SECURITY;


--
-- Name: request_logs_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.request_logs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: request_logs_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.request_logs_id_seq OWNED BY public.request_logs.id;


--
-- Name: reseller_pricing; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.reseller_pricing (
    id bigint NOT NULL,
    org_id text,
    model_name text,
    markup_pct numeric(5,2) DEFAULT 15.00 NOT NULL,
    fixed_input_per_m numeric(12,8),
    fixed_output_per_m numeric(12,8),
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT reseller_pricing_markup_pct_check CHECK ((markup_pct >= (0)::numeric))
);


--
-- Name: reseller_pricing_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.reseller_pricing_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: reseller_pricing_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.reseller_pricing_id_seq OWNED BY public.reseller_pricing.id;


--
-- Name: routing_rules; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.routing_rules (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    match_expr text NOT NULL,
    target_model text NOT NULL,
    priority integer DEFAULT 0 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: scim_identities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scim_identities (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    scim_user_id text NOT NULL,
    external_id text DEFAULT ''::text NOT NULL,
    admin_user_id uuid NOT NULL,
    user_name text NOT NULL,
    given_name text DEFAULT ''::text NOT NULL,
    family_name text DEFAULT ''::text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_synced_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT scim_identities_user_name_check CHECK ((user_name <> ''::text))
);


--
-- Name: scim_tokens; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scim_tokens (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    token_hash text NOT NULL,
    label text DEFAULT ''::text NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    revoked_at timestamp with time zone,
    CONSTRAINT scim_tokens_token_hash_check CHECK ((token_hash <> ''::text))
);


--
-- Name: session_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.session_keys (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    key_hash text NOT NULL,
    org_id uuid NOT NULL,
    parent_api_key_id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    labels jsonb DEFAULT '{}'::jsonb NOT NULL,
    labels_locked boolean DEFAULT true NOT NULL,
    max_tokens bigint,
    max_cost_usd numeric(12,6),
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    outcome text,
    exit_code integer,
    duration_ms bigint,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_keys_outcome_check CHECK ((outcome = ANY (ARRAY['success'::text, 'failed'::text, 'canceled'::text])))
);


--
-- Name: session_spend; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.session_spend (
    session_key_id uuid NOT NULL,
    spent_micro_usd bigint DEFAULT 0 NOT NULL,
    reserved_micro_usd bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_spend_reserved_micro_usd_check CHECK ((reserved_micro_usd >= 0))
);


--
-- Name: sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.sessions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    client_session text,
    tags jsonb DEFAULT '{}'::jsonb NOT NULL,
    fallback_model text DEFAULT 'smart'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    home_region text DEFAULT current_setting('app.region'::text, true) NOT NULL
);

ALTER TABLE ONLY public.sessions FORCE ROW LEVEL SECURITY;


--
-- Name: settlement_jobs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.settlement_jobs (
    id bigint NOT NULL,
    org_id text NOT NULL,
    request_id text NOT NULL,
    charge_kind text NOT NULL,
    amount_cents bigint DEFAULT 0 NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    payload jsonb,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    amount_micro_usd bigint DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    allowance_id bigint,
    invocation_id uuid,
    CONSTRAINT settlement_jobs_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'processing'::text, 'retry'::text, 'settled'::text, 'requires_attention'::text, 'pending_price'::text, 'unknown'::text])))
);


--
-- Name: settlement_jobs_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.settlement_jobs ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.settlement_jobs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: team_budgets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_budgets (
    team_id uuid NOT NULL,
    monthly_limit_usd numeric(12,2) NOT NULL,
    hard_limit boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: team_model_whitelist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_model_whitelist (
    id bigint NOT NULL,
    team_id uuid NOT NULL,
    model_name text NOT NULL,
    allowed boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: team_model_whitelist_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.team_model_whitelist_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: team_model_whitelist_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.team_model_whitelist_id_seq OWNED BY public.team_model_whitelist.id;


--
-- Name: team_retention_policies; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_retention_policies (
    team_id uuid NOT NULL,
    request_logs_days integer,
    cache_entries_days integer,
    lineage_days integer,
    backup_snapshots_days integer,
    redact_content boolean DEFAULT true NOT NULL,
    cold_destination text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT team_retention_days_positive CHECK ((((request_logs_days IS NULL) OR (request_logs_days >= 1)) AND ((cache_entries_days IS NULL) OR (cache_entries_days >= 1)) AND ((lineage_days IS NULL) OR (lineage_days >= 1)) AND ((backup_snapshots_days IS NULL) OR (backup_snapshots_days >= 1)))),
    CONSTRAINT team_retention_destination_scheme CHECK (((cold_destination = ''::text) OR (cold_destination ~~ 'file:///%'::text) OR (cold_destination ~~ 's3://%'::text)))
);


--
-- Name: team_spend_monthly; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_spend_monthly (
    team_id uuid NOT NULL,
    period text NOT NULL,
    spend_usd numeric(12,6) DEFAULT 0 NOT NULL,
    request_count integer DEFAULT 0 NOT NULL,
    spend_micro_usd bigint DEFAULT 0 NOT NULL,
    reserved_micro_usd bigint DEFAULT 0 NOT NULL,
    CONSTRAINT team_spend_monthly_reserved_micro_usd_check CHECK ((reserved_micro_usd >= 0))
);


--
-- Name: telemetry_consent; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.telemetry_consent (
    id integer DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    endpoint text DEFAULT ''::text NOT NULL,
    metrics_mask text[] DEFAULT '{aggregate_counts,cost_usd}'::text[] NOT NULL,
    consented_by text DEFAULT ''::text NOT NULL,
    consented_at timestamp with time zone,
    CONSTRAINT telemetry_consent_id_check CHECK ((id = 1))
);


--
-- Name: tool_call_invocations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tool_call_invocations (
    id bigint NOT NULL,
    request_id text NOT NULL,
    org_id uuid NOT NULL,
    seq integer NOT NULL,
    call_id text,
    tool_name text NOT NULL,
    arguments text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    invocation_id uuid
);


--
-- Name: tool_call_invocations_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.tool_call_invocations ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.tool_call_invocations_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: tool_calls; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tool_calls (
    id bigint NOT NULL,
    request_id text NOT NULL,
    org_id uuid NOT NULL,
    task_id text,
    model_used text DEFAULT ''::text NOT NULL,
    tool_name text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    invocation_id uuid
);


--
-- Name: tool_calls_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.tool_calls ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.tool_calls_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: tool_policies; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tool_policies (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    subject text DEFAULT '*'::text NOT NULL,
    tool text DEFAULT '*'::text NOT NULL,
    action text NOT NULL,
    priority integer DEFAULT 100 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    server text DEFAULT '*'::text NOT NULL,
    rules jsonb,
    CONSTRAINT tool_policies_action_check CHECK ((action = ANY (ARRAY['allow'::text, 'deny'::text]))),
    CONSTRAINT tool_policies_name_check CHECK (((name <> ''::text) AND (name = lower(name)) AND (name ~ '^[a-z0-9][a-z0-9_-]*$'::text))),
    CONSTRAINT tool_policies_priority_check CHECK (((priority >= 0) AND (priority <= 1000))),
    CONSTRAINT tool_policies_rules_check CHECK (((rules IS NULL) OR (jsonb_typeof(rules) = 'object'::text))),
    CONSTRAINT tool_policies_server_check CHECK ((server <> ''::text)),
    CONSTRAINT tool_policies_subject_check CHECK ((subject <> ''::text)),
    CONSTRAINT tool_policies_tool_check CHECK ((tool <> ''::text))
);


--
-- Name: webhook_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_deliveries (
    id bigint NOT NULL,
    subscription_id uuid NOT NULL,
    event_type text NOT NULL,
    payload jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    last_response integer,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: webhook_deliveries_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.webhook_deliveries_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: webhook_deliveries_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.webhook_deliveries_id_seq OWNED BY public.webhook_deliveries.id;


--
-- Name: webhook_subscriptions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.webhook_subscriptions (
    id uuid NOT NULL,
    org_id text NOT NULL,
    url text NOT NULL,
    events text[] DEFAULT ARRAY['*'::text] NOT NULL,
    secret text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    max_retries integer DEFAULT 5 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
--
-- Name: canary_rollouts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.canary_rollouts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    name text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    current_version integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT canary_rollouts_pkey PRIMARY KEY (id),
    CONSTRAINT canary_rollouts_current_version_check CHECK ((current_version >= 1)),
    CONSTRAINT canary_rollouts_name_check CHECK ((name <> ''::text))
);

--
-- Name: canary_rollout_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.canary_rollout_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    rollout_id uuid NOT NULL,
    org_id uuid NOT NULL,
    version integer NOT NULL,
    base_model text NOT NULL,
    canary_model text NOT NULL,
    percent integer NOT NULL,
    label text DEFAULT 'draft'::text NOT NULL,
    created_by text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT canary_rollout_versions_pkey PRIMARY KEY (id),
    CONSTRAINT canary_rollout_versions_label_check CHECK ((label = ANY (ARRAY['draft'::text, 'active'::text]))),
    CONSTRAINT canary_rollout_versions_percent_check CHECK ((percent >= 1 AND percent <= 99)),
    CONSTRAINT canary_rollout_versions_base_ne_canary_check CHECK ((base_model <> canary_model))
);

--
-- Name: org_credential_pool_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.org_credential_pool_state (
    credential_id uuid NOT NULL,
    org_id uuid NOT NULL,
    key_version integer NOT NULL,
    quarantined_until timestamp with time zone NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_credential_pool_state_pkey PRIMARY KEY (credential_id),
    CONSTRAINT org_credential_pool_state_key_version_check CHECK ((key_version >= 1))
);

--
-- Name: batch_files; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.batch_files (
    id text NOT NULL,
    org_id text NOT NULL,
    filename text DEFAULT ''::text NOT NULL,
    purpose text NOT NULL,
    bytes bigint NOT NULL,
    content bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT batch_files_pkey PRIMARY KEY (id),
    CONSTRAINT batch_files_purpose_check CHECK ((purpose = ANY (ARRAY['batch'::text, 'batch.output'::text, 'batch.error'::text]))),
    CONSTRAINT batch_files_bytes_check CHECK ((bytes >= 0))
);

--
-- Name: batch_jobs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.batch_jobs (
    id text NOT NULL,
    org_id text NOT NULL,
    api_key_id text DEFAULT ''::text NOT NULL,
    input_file_id text NOT NULL,
    endpoint text NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    metadata jsonb,
    status text DEFAULT 'validating'::text NOT NULL,
    total_count integer DEFAULT 0 NOT NULL,
    completed_count integer DEFAULT 0 NOT NULL,
    failed_count integer DEFAULT 0 NOT NULL,
    output_file_id text,
    error_file_id text,
    cancel_requested_at timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT batch_jobs_pkey PRIMARY KEY (id),
    CONSTRAINT batch_jobs_status_check CHECK ((status = ANY (ARRAY['validating'::text, 'in_progress'::text, 'finalizing'::text, 'completed'::text, 'failed'::text, 'cancelling'::text, 'cancelled'::text, 'expired'::text]))),
    CONSTRAINT batch_jobs_counts_check CHECK (((completed_count >= 0) AND (failed_count >= 0) AND (total_count >= (completed_count + failed_count))))
);

--
-- Name: batch_lines; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.batch_lines (
    batch_id text NOT NULL,
    line_no integer NOT NULL,
    custom_id text DEFAULT ''::text NOT NULL,
    request_id text NOT NULL,
    request_body jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    response_code integer,
    response_body jsonb,
    error text,
    CONSTRAINT batch_lines_pkey PRIMARY KEY (batch_id, line_no),
    CONSTRAINT batch_lines_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'done'::text, 'failed'::text])))
);

--
-- Name: revoked_admin_sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.revoked_admin_sessions (
    session_id TEXT PRIMARY KEY,
    revoked_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);

--
-- Name: request_payload_grants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_payload_grants (
    id uuid PRIMARY KEY,
    token_hash bytea NOT NULL UNIQUE,
    grantor_root uuid NOT NULL,
    grantee uuid NOT NULL,
    org_id uuid NOT NULL,
    request_id text,
    scope text NOT NULL CHECK (scope IN ('payload.read', 'payload.read_originals')),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (expires_at > created_at),
    request_row_key bigint
);

--
-- Name: partial_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.partial_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
    org_id uuid NOT NULL,
    partial_id uuid NOT NULL,
    version integer NOT NULL CHECK (version >= 1),
    body text NOT NULL CHECK (body <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (partial_id, version)
);

--
-- Name: policy_prompt_pins; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.policy_prompt_pins (
    org_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    policy_version integer NOT NULL,
    ref text NOT NULL,
    prompt_version text NOT NULL,
    body text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, policy_id, policy_version, ref)
);

--
-- Name: sso_group_role_rules; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.sso_group_role_rules (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL,
    group_name text NOT NULL CHECK (group_name <> '' AND char_length(group_name) <= 256),
    effect text NOT NULL CHECK (effect IN ('grant', 'deny')),
    role text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT sso_group_role_rules_role_check CHECK (
        (effect = 'grant' AND role IS NOT NULL) OR (effect = 'deny' AND role IS NULL)
    ),


    CONSTRAINT sso_group_role_rules_org_group_effect_key UNIQUE (org_id, group_name, effect)
);

--
-- Name: sso_role_grants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.sso_role_grants (
    org_id uuid NOT NULL,
    user_id uuid NOT NULL,
    role text NOT NULL,
    granted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, user_id)
);

--
-- Name: guard_pack_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.guard_pack_state (
    id integer PRIMARY KEY CHECK (id = 1),
    active_version text NOT NULL,
    previous_version text NOT NULL DEFAULT '',
    updated_by text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    active_manifest_sha256 text NOT NULL DEFAULT '',
    previous_manifest_sha256 text NOT NULL DEFAULT ''
);

--
-- Name: principal_delegations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.principal_delegations (
    id uuid PRIMARY KEY,
    org_id uuid NOT NULL,
    grantor_type text NOT NULL CHECK (grantor_type IN ('admin', 'root')),
    grantor_id uuid NOT NULL,
    subject_type text NOT NULL CHECK (subject_type IN ('agent', 'ci')),
    subject_id uuid NOT NULL,
    permissions text[] NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    CHECK (expires_at > created_at)
);

--
-- Name: approval_operations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.approval_operations (
    id uuid PRIMARY KEY,
    operation_id text NOT NULL,
    org_id uuid NOT NULL,
    project_id text NOT NULL DEFAULT '',
    step_index integer NOT NULL DEFAULT 0,
    turn_id text NOT NULL DEFAULT '',
    initiator text NOT NULL,
    initiator_kind text NOT NULL CHECK (initiator_kind IN ('human', 'agent', 'service', 'ci')),
    server_name text NOT NULL,
    tool_name text NOT NULL,
    args_digest text NOT NULL,
    policy_ref text NOT NULL DEFAULT '',
    ttl_secs double precision NOT NULL CHECK (ttl_secs >= 0),
    requires_different_human boolean NOT NULL DEFAULT false,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'approved', 'rejected', 'expired', 'cancelled')),
    outcome text,
    approver text,
    decided_at timestamptz,
    recheck_required boolean NOT NULL DEFAULT false,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),


    CONSTRAINT approval_operations_decision_shape CHECK (
        (state IN ('approved', 'rejected')
             AND outcome = state AND approver IS NOT NULL AND decided_at IS NOT NULL)
        OR (state IN ('pending', 'expired', 'cancelled')
             AND outcome IS NULL AND approver IS NULL AND decided_at IS NULL)
    )
);

--
-- Name: rates_catalog_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.rates_catalog_state (
    id integer PRIMARY KEY CHECK (id = 1),
    catalog_version text NOT NULL,
    catalog_digest text NOT NULL,
    pack_sha256 text NOT NULL,
    pack_json bytea NOT NULL,
    activated_by text NOT NULL DEFAULT '',
    activated_at timestamptz NOT NULL DEFAULT now()
);

--
-- Name: secevents_documents; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.secevents_documents (
	org_id         TEXT        NOT NULL,
	event_id       TEXT        NOT NULL,
	schema_version INT         NOT NULL,
	event_type     TEXT        NOT NULL,
	occurred_at    TIMESTAMPTZ NOT NULL,
	document       JSONB       NOT NULL,
	recorded_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (org_id, event_id)
);

--
-- Name: inventory_assets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.inventory_assets (
	org_id        TEXT        NOT NULL,
	asset_key     TEXT        NOT NULL,
	kind          TEXT        NOT NULL,
	payload       JSONB       NOT NULL,
	source        TEXT        NOT NULL,
	confidence    TEXT        NOT NULL,
	first_seen    TIMESTAMPTZ NOT NULL,
	last_seen     TIMESTAMPTZ NOT NULL,
	tombstone     BOOLEAN     NOT NULL DEFAULT false,
	tombstoned_at TIMESTAMPTZ,
	PRIMARY KEY (org_id, asset_key, kind),
	CONSTRAINT chk_inventory_assets_kind CHECK (kind = ANY (ARRAY['agent'::text, 'service'::text, 'mcp_server'::text, 'tool'::text, 'model'::text, 'provider'::text])),
	CONSTRAINT chk_inventory_assets_confidence CHECK (confidence = ANY (ARRAY['high'::text, 'low'::text])),
	CONSTRAINT chk_inventory_assets_tombstone CHECK (NOT tombstone OR tombstoned_at IS NOT NULL)
);

--
-- Name: fleet_installations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.fleet_installations (
	org_id            TEXT        NOT NULL,
	deployment_id     TEXT        NOT NULL,
	state             TEXT        NOT NULL,
	caps              JSONB       NOT NULL,
	enrolled_at       TIMESTAMPTZ NOT NULL,
	caps_updated_at   TIMESTAMPTZ NOT NULL,
	last_heartbeat_at TIMESTAMPTZ,
	revoked_at        TIMESTAMPTZ,
	revocation_reason TEXT        NOT NULL DEFAULT '',
	PRIMARY KEY (org_id, deployment_id),
	CONSTRAINT chk_fleet_installations_state CHECK (state = ANY (ARRAY['enrolled'::text, 'active'::text, 'stale'::text, 'revoked'::text])),
	CONSTRAINT chk_fleet_installations_revoked_stamp CHECK (state <> 'revoked'::text OR revoked_at IS NOT NULL),
	CONSTRAINT chk_fleet_installations_not_revoked_stamp CHECK (state = 'revoked'::text OR revoked_at IS NULL)
);

--
-- Name: dataclass_taxonomies; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dataclass_taxonomies (
    org_id     uuid        NOT NULL,
    version    bigint      NOT NULL DEFAULT 1,
    labels     jsonb       NOT NULL DEFAULT '[]'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT now(),
    updated_by text        NOT NULL DEFAULT '',
    PRIMARY KEY (org_id)
);

--
-- Name: security_inbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.security_inbox (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    org_id uuid NOT NULL,
    group_key text NOT NULL,
    summary text DEFAULT ''::text NOT NULL,
    severity text NOT NULL,
    confidence double precision NOT NULL,
    status text DEFAULT 'new'::text NOT NULL,
    assignee uuid,
    first_seen timestamp with time zone NOT NULL,
    last_seen timestamp with time zone NOT NULL,
    event_count bigint DEFAULT 1 NOT NULL,
    first_event_id text NOT NULL,
    last_event_id text NOT NULL,
    evidence jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT security_inbox_pkey PRIMARY KEY (id),
    CONSTRAINT security_inbox_org_group_key_key UNIQUE (org_id, group_key),
    CONSTRAINT security_inbox_severity_dict CHECK (severity = ANY (ARRAY['low'::text, 'medium'::text, 'high'::text])),
    CONSTRAINT security_inbox_confidence_range CHECK ((confidence >= (0)::double precision) AND (confidence <= (1)::double precision)),
    CONSTRAINT security_inbox_status_dict CHECK (status = ANY (ARRAY['new'::text, 'acknowledged'::text, 'in_progress'::text, 'resolved'::text, 'dismissed'::text]))
);

--
-- Name: request_admissions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_admissions (
    invocation_id uuid PRIMARY KEY,
    org_id text NOT NULL,
    kind text NOT NULL,
    client_request_id text,
    session_id text,
    api_key_id bigint,
    session_key_id bigint,
    model_requested text,
    state text NOT NULL DEFAULT 'admitted',
    admitted_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    resolve_reason text,
    CONSTRAINT request_admissions_state_check
        CHECK (state IN ('admitted', 'voided', 'reconciled', 'unresolved')),
    CONSTRAINT request_admissions_kind_check
        CHECK (kind IN ('chat', 'stream', 'judge', 'shadow'))
);

--
-- Name: request_terminal_facts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_terminal_facts (
    invocation_id uuid NOT NULL,
    org_id text NOT NULL,
    kind text NOT NULL,
    client_request_id text,
    event jsonb NOT NULL,
    committed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT request_terminal_facts_pkey PRIMARY KEY (invocation_id),
    CONSTRAINT request_terminal_facts_kind_check
        CHECK (kind IN ('chat', 'stream', 'judge', 'shadow'))
);

--
-- Name: dimensional_components; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dimensional_components (
    org_id                uuid        NOT NULL,
    tenant_id             text        NOT NULL,
    event_id              text        NOT NULL,
    component_id          text        NOT NULL,
    request_id            text        NOT NULL,
    task_id               text        NOT NULL DEFAULT '',
    meter                 text        NOT NULL,
    unit                  text        NOT NULL,
    quantity_text         text,
    bounds_lower_text     text,
    bounds_upper_text     text,
    source_kind           text        NOT NULL,
    source_ref            text        NOT NULL,
    method                text        NOT NULL,
    formula               text        NOT NULL DEFAULT '',
    factor_version        text        NOT NULL DEFAULT '',
    event_time_unix       numeric     NOT NULL,
    event_time_nanos      integer     NOT NULL,
    effective_time_unix   numeric     NOT NULL,
    effective_time_nanos  integer     NOT NULL,
    boundary              text        NOT NULL,
    allocation_basis      text        NOT NULL DEFAULT '',
    precision_kind        text        NOT NULL,
    lifecycle             text        NOT NULL,
    corrects_component_id text        NOT NULL DEFAULT '',
    coverage_meters       text[]      NOT NULL DEFAULT '{}',
    created_at            timestamptz NOT NULL DEFAULT now(),
    corrects_event_id text,
    csv_external_id text,
    method_inputs jsonb,
    event_time_unix_i bigint GENERATED ALWAYS AS (
        CASE
            WHEN event_time_unix >= '-9223372036854775808'::numeric
             AND event_time_unix <= '9223372036854775807'::numeric
            THEN floor(event_time_unix)::bigint
        END
    ) STORED,
    PRIMARY KEY (org_id, tenant_id, event_id, component_id),
    CONSTRAINT dimensional_components_precision_check
        CHECK (precision_kind = ANY (ARRAY['exact'::text, 'estimated'::text, 'unknown'::text])),
    CONSTRAINT dimensional_components_boundary_check
        CHECK (boundary = ANY (ARRAY['measurement'::text, 'allocation'::text])),
    CONSTRAINT dimensional_components_lifecycle_check
        CHECK (lifecycle = ANY (ARRAY['provisional'::text, 'final'::text, 'corrected'::text]))
);

--
-- Name: dimensional_meters; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dimensional_meters (
    org_id       uuid        NOT NULL,
    meter        text        NOT NULL,
    version      integer     NOT NULL,
    unit         text        NOT NULL,
    description  text        NOT NULL DEFAULT '',
    source_kind  text        NOT NULL,
    source_ref   text        NOT NULL,
    boundary     text        NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, meter, version),
    CONSTRAINT dimensional_meters_boundary_check
        CHECK (boundary = ANY (ARRAY['measurement'::text, 'allocation'::text])),
    CONSTRAINT dimensional_meters_version_check
        CHECK (version > 0)
);

--
-- Name: request_attempt_sets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_attempt_sets (
    row_key bigint PRIMARY KEY,
    org_id uuid NOT NULL,
    invocation_id uuid NOT NULL,
    admission_org text GENERATED ALWAYS AS (org_id::text) STORED,
    schema_version integer NOT NULL CHECK (schema_version > 0),
    coverage text NOT NULL CHECK (coverage IN ('complete','partial')),
    sealed_at timestamptz NOT NULL DEFAULT now(),
    seal_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    UNIQUE (org_id, invocation_id)
);

--
-- Name: request_attempts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.request_attempts (
    org_id uuid NOT NULL,
    invocation_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 1 AND 256),
    hop integer NOT NULL CHECK (hop > 0),
    pass integer NOT NULL CHECK (pass > 0),
    candidate_id text NOT NULL CHECK (candidate_id ~ '^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$'),
    provider text NOT NULL CHECK (provider ~ '^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$'),
    model_requested text NOT NULL CHECK (model_requested ~ '^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$'),
    outcome text NOT NULL CHECK (outcome IN ('executed','not_executed','unknown')),
    no_send boolean NOT NULL CHECK (no_send = (outcome = 'not_executed')),
    http_status integer CHECK (http_status BETWEEN 100 AND 599 AND outcome = 'executed'),
    termination text NOT NULL CHECK (termination IN ('unknown','completed','client_cancel','upstream_error','idle_timeout','policy_denied','hedge_lost')),
    error_class text NOT NULL CHECK (error_class IN ('','transport','upstream','timeout','canceled','policy','retry_suppressed_executed_outcome','retry_suppressed_unknown_outcome')),
    start_ms bigint CHECK (start_ms > 0),
    first_byte_ms bigint CHECK (first_byte_ms > 0),
    end_ms bigint CHECK (end_ms > 0),
    CHECK (start_ms <= end_ms AND start_ms <= first_byte_ms AND first_byte_ms <= end_ms),
    continuation uuid NOT NULL DEFAULT gen_random_uuid(),
    PRIMARY KEY (org_id, invocation_id, ordinal),
    UNIQUE (org_id, invocation_id, continuation)
);

--
-- Name: dimensional_methods; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dimensional_methods (
    org_id uuid NOT NULL,
    method_id text NOT NULL,
    version integer NOT NULL CHECK (version > 0),
    document bytea NOT NULL CHECK (octet_length(document) BETWEEN 1 AND 8192),
    digest text GENERATED ALWAYS AS (encode(sha256(document), 'hex')) STORED,
    PRIMARY KEY (org_id, method_id, version)
);

--
-- Name: eco_units; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.eco_units (
    org_id             uuid        NOT NULL,
    unit               text        NOT NULL,
    version            integer     NOT NULL,
    co2e_unit          text        NOT NULL,
    co2e_quantity_text text        NOT NULL,
    per_text           text        NOT NULL,
    factor_id          text        NOT NULL,
    factor_version     integer     NOT NULL,
    uncertainty_class  text        NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, unit, version),
    CONSTRAINT eco_units_version_check CHECK (version > 0),
    CONSTRAINT eco_units_co2e_unit_check CHECK (co2e_unit = 'gCO2e'::text),
    CONSTRAINT eco_units_factor_version_check CHECK (factor_version > 0),
    CONSTRAINT eco_units_uncertainty_class_check
        CHECK (uncertainty_class = ANY (ARRAY['measured'::text, 'modeled'::text]))
);

--
-- Name: carbon_credit_certificates; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.carbon_credit_certificates (
    org_id                     uuid        NOT NULL,
    registry_id                text        NOT NULL,
    serial                     text        NOT NULL,
    vintage                    integer     NOT NULL,
    quantity_text              text        NOT NULL,
    retirement_evidence_digest text,
    issued_at                  timestamptz NOT NULL,
    retired_at                 timestamptz,
    status                     text        NOT NULL,
    recorded_at                timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, registry_id, serial),
    CONSTRAINT carbon_credit_certificates_vintage_check
        CHECK (vintage BETWEEN 1 AND 9999),
    CONSTRAINT carbon_credit_certificates_status_check
        CHECK (status = ANY (ARRAY['recorded'::text, 'retired'::text, 'expired'::text, 'revoked'::text])),
    CONSTRAINT carbon_credit_certificates_digest_check
        CHECK (retirement_evidence_digest IS NULL OR retirement_evidence_digest ~ '^[0-9a-f]{64}$'),


    CONSTRAINT carbon_credit_certificates_retirement_check
        CHECK ((status = 'recorded'::text) = (retired_at IS NULL)
            AND (status = 'recorded'::text) = (retirement_evidence_digest IS NULL)),
    CONSTRAINT carbon_credit_certificates_retired_at_check
        CHECK (retired_at IS NULL OR retired_at >= issued_at)
);

--
-- Name: dimensional_reports; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.dimensional_reports (
    org_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    definition_version integer NOT NULL CHECK (definition_version = 1),
    request_id text NOT NULL CHECK (octet_length(request_id) BETWEEN 1 AND 128),

    window_from text NOT NULL CHECK (octet_length(window_from) BETWEEN 20 AND 30),
    window_to text NOT NULL CHECK (octet_length(window_to) BETWEEN 20 AND 30),
    PRIMARY KEY (org_id, owner_id)
);

-- Name: admin_audit_logs seq; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_audit_logs ALTER COLUMN seq SET DEFAULT nextval('public.admin_audit_logs_seq_seq'::regclass);


--
-- Name: api_key_model_whitelist id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_key_model_whitelist ALTER COLUMN id SET DEFAULT nextval('public.api_key_model_whitelist_id_seq'::regclass);


--
-- Name: classifier_ab_assignments id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_ab_assignments ALTER COLUMN id SET DEFAULT nextval('public.classifier_ab_assignments_id_seq'::regclass);


--
-- Name: classifier_cache id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_cache ALTER COLUMN id SET DEFAULT nextval('public.classifier_cache_id_seq'::regclass);


--
-- Name: classifier_feedback id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_feedback ALTER COLUMN id SET DEFAULT nextval('public.classifier_feedback_id_seq'::regclass);


--
-- Name: credit_transactions id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_transactions ALTER COLUMN id SET DEFAULT nextval('public.credit_transactions_id_seq'::regclass);


--
-- Name: evalgate_results id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.evalgate_results ALTER COLUMN id SET DEFAULT nextval('public.evalgate_results_id_seq'::regclass);


--
-- Name: lineage_outbox id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.lineage_outbox ALTER COLUMN id SET DEFAULT nextval('public.lineage_outbox_id_seq'::regclass);


--
-- Name: messages id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messages ALTER COLUMN id SET DEFAULT nextval('public.messages_id_seq'::regclass);


--
-- Name: models_pricing id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_pricing ALTER COLUMN id SET DEFAULT nextval('public.models_pricing_id_seq'::regclass);


--
-- Name: models_registry id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_registry ALTER COLUMN id SET DEFAULT nextval('public.models_registry_id_seq'::regclass);


--
-- Name: request_lineage id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_lineage ALTER COLUMN id SET DEFAULT nextval('public.request_lineage_id_seq'::regclass);


--
-- Name: request_logs id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_logs ALTER COLUMN id SET DEFAULT nextval('public.request_logs_id_seq'::regclass);


--
-- Name: reseller_pricing id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reseller_pricing ALTER COLUMN id SET DEFAULT nextval('public.reseller_pricing_id_seq'::regclass);


--
-- Name: team_model_whitelist id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_model_whitelist ALTER COLUMN id SET DEFAULT nextval('public.team_model_whitelist_id_seq'::regclass);


--
-- Name: webhook_deliveries id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries ALTER COLUMN id SET DEFAULT nextval('public.webhook_deliveries_id_seq'::regclass);


--
-- Data for Name: a2a_agents; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: ab_assignments; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: ab_experiments; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: admin_audit_logs; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: admin_audit_outbox; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: admin_org_memberships; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: admin_users; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: agent_budgets; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: agent_keys; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: agent_profiles; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: agent_spend_daily; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: analytics_rollup_hourly; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: analytics_views; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: api_key_model_whitelist; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: api_keys; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: budget_allowances; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: cache_entries; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: carbon_factors; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: classifier_ab_assignments; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: classifier_cache; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: classifier_feedback; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: compliance_reports; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: credit_transactions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: developer_users; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: evalgate_results; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: event_inbox; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: jit_access; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: key_rate_limits; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: label_policies; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: label_rollup_hourly; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: license_activation; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: lineage_outbox; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: log_export_watermark; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.log_export_watermark VALUES (1, 0, '2026-10-12 02:12:06.266949+00');


--
-- Data for Name: marketplace_listings; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: mcp_server_credentials; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: mcp_server_grants; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: mcp_servers; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: mcp_user_credentials; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: member_invites; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: messages; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: model_aliases; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: models_pricing; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.models_pricing VALUES (1, 'openai', 'gpt-4o', 2.500000, 10.000000, 3.750000, 1.250000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (2, 'openai', 'gpt-4o-mini', 0.150000, 0.600000, 0.375000, 0.075000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (3, 'openai', 'gpt-4-turbo', 10.000000, 30.000000, 0.000000, 0.000000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (4, 'openai', 'gpt-4', 30.000000, 60.000000, 0.000000, 0.000000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (5, 'openai', 'gpt-3.5-turbo', 0.500000, 1.500000, 0.000000, 0.000000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (6, 'anthropic', 'claude-3-opus', 15.000000, 75.000000, 18.750000, 1.500000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (7, 'anthropic', 'claude-3-sonnet', 3.000000, 15.000000, 3.750000, 0.750000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (8, 'anthropic', 'claude-3-haiku', 0.250000, 1.250000, 0.375000, 0.030000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);
INSERT INTO public.models_pricing VALUES (9, 'anthropic', 'claude-3.5-sonnet', 3.000000, 15.000000, 3.750000, 0.750000, '2026-09-07 01:08:04.872164+00', NULL, 'seed', NULL, NULL);


--
-- Data for Name: models_registry; Type: TABLE DATA; Schema: public; Owner: -
--

-- Intentionally empty: a fresh install lists only models the operator configures.


--
-- Data for Name: org_caps; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_credits; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_custom_models; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_home_region; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_lineage_keys; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_onboarding; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_provider_credentials; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_sovereignty_policy; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_verticals; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: organizations; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: organizations_teams; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: partials; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: partner_api_keys; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: plugins_registry; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_attachments; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_decisions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_packs; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_pipelines; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_templates; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_versions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: prompt_labels; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: prompt_versions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: prompts; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: provider_jurisdictions; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.provider_jurisdictions VALUES ('openai', 'US', 'US', '{US,EU,JP}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('anthropic', 'US', 'US', '{US,EU}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('sakana', 'JP', 'JP', '{JP}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('sarvam', 'IN', 'IN', '{IN}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('mistral', 'EU', 'EU', '{EU}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('falcon', 'AE', 'AE', '{AE}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('openai-compat', 'US', 'US', '{US}', '', '2026-09-07 01:08:05.592139+00');
INSERT INTO public.provider_jurisdictions VALUES ('llamacpp', 'ONPREM', 'self-hosted', '{}', '', '2026-09-07 01:08:06.829027+00');
INSERT INTO public.provider_jurisdictions VALUES ('zai-coding', 'SG', 'SG', '{}', '', '2026-09-07 01:08:08.600003+00');


--

INSERT INTO public.provider_jurisdictions (provider, corp_country, default_inference_region, data_center_regions, notes) VALUES
    ('azure-openai', 'US', 'US', '{US,EU,JP}', 'R108-02: Azure OpenAI, Entra ID client-credentials; JSON secret per org credential; residency = models_registry.region country (D2/D4/D6 2026-10-16)'),
    ('bedrock', 'US', 'US', '{US,EU,JP}', 'R108 registry stub only — NO adapter yet (R108-03); chk_provider intentionally unchanged for bedrock'),
    ('vertex', 'US', 'US', '{US,EU,JP}', 'R108 registry stub only — NO adapter yet (R108-04); chk_provider intentionally unchanged for vertex');

-- Data for Name: region_daily_rollup; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: region_rollup_ingest; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_lineage; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_logs; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: reseller_pricing; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.reseller_pricing VALUES (1, NULL, NULL, 15.00, NULL, NULL, true, '2026-09-07 01:08:08.06884+00', '2026-09-07 01:08:08.06884+00');


--
-- Data for Name: routing_rules; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: scim_identities; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: scim_tokens; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: session_keys; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: session_spend; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: sessions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: settlement_jobs; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: team_budgets; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: team_model_whitelist; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: team_retention_policies; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: team_spend_monthly; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: telemetry_consent; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.telemetry_consent VALUES (1, false, '', '{aggregate_counts,cost_usd}', '', NULL);


--
-- Data for Name: tool_call_invocations; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: tool_calls; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: tool_policies; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: webhook_deliveries; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: webhook_subscriptions; Type: TABLE DATA; Schema: public; Owner: -
--


--
--
-- Data for Name: canary_rollouts; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: canary_rollout_versions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: org_credential_pool_state; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: batch_files; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: batch_jobs; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: batch_lines; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: revoked_admin_sessions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_payload_grants; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: partial_versions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: policy_prompt_pins; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: sso_group_role_rules; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: sso_role_grants; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: guard_pack_state; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: principal_delegations; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: approval_operations; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: rates_catalog_state; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: secevents_documents; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: inventory_assets; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: fleet_installations; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: dataclass_taxonomies; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: security_inbox; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_admissions; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_terminal_facts; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: dimensional_components; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: dimensional_meters; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_attempt_sets; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: request_attempts; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: dimensional_methods; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: eco_units; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: carbon_credit_certificates; Type: TABLE DATA; Schema: public; Owner: -
--


--
-- Data for Name: dimensional_reports; Type: TABLE DATA; Schema: public; Owner: -
--


-- Name: admin_audit_logs_seq_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.admin_audit_logs_seq_seq', 1, false);


--
-- Name: api_key_model_whitelist_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.api_key_model_whitelist_id_seq', 1, false);


--
-- Name: budget_allowances_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.budget_allowances_id_seq', 1, false);


--
-- Name: classifier_ab_assignments_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.classifier_ab_assignments_id_seq', 1, false);


--
-- Name: classifier_cache_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.classifier_cache_id_seq', 1, false);


--
-- Name: classifier_feedback_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.classifier_feedback_id_seq', 1, false);


--
-- Name: credit_transactions_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.credit_transactions_id_seq', 1, false);


--
-- Name: evalgate_results_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.evalgate_results_id_seq', 1, false);


--
-- Name: event_inbox_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.event_inbox_id_seq', 1, false);


--
-- Name: lineage_outbox_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.lineage_outbox_id_seq', 1, false);


--
-- Name: messages_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.messages_id_seq', 1, false);


--
-- Name: models_pricing_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.models_pricing_id_seq', 9, true);


--
-- Name: models_registry_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.models_registry_id_seq', 1, false);


--
-- Name: org_custom_models_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.org_custom_models_id_seq', 1, false);


--
-- Name: request_lineage_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.request_lineage_id_seq', 1, false);


--
-- Name: request_logs_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.request_logs_id_seq', 1, false);


--
-- Name: reseller_pricing_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.reseller_pricing_id_seq', 1, true);


--
-- Name: settlement_jobs_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.settlement_jobs_id_seq', 1, false);


--
-- Name: team_model_whitelist_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.team_model_whitelist_id_seq', 1, false);


--
-- Name: tool_call_invocations_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.tool_call_invocations_id_seq', 1, false);


--
-- Name: tool_calls_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.tool_calls_id_seq', 1, false);


--
-- Name: webhook_deliveries_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.webhook_deliveries_id_seq', 1, false);


--
-- Name: a2a_agents a2a_agents_org_name_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.a2a_agents
    ADD CONSTRAINT a2a_agents_org_name_unique UNIQUE (org_id, name);


--
-- Name: a2a_agents a2a_agents_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.a2a_agents
    ADD CONSTRAINT a2a_agents_pkey PRIMARY KEY (id);


--
-- Name: ab_assignments ab_assignments_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_assignments
    ADD CONSTRAINT ab_assignments_pkey PRIMARY KEY (experiment_id, org_id);


--
-- Name: ab_experiments ab_experiments_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_experiments
    ADD CONSTRAINT ab_experiments_name_key UNIQUE (name);


--
-- Name: ab_experiments ab_experiments_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_experiments
    ADD CONSTRAINT ab_experiments_pkey PRIMARY KEY (id);


--
-- Name: admin_audit_logs admin_audit_logs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_audit_logs
    ADD CONSTRAINT admin_audit_logs_pkey PRIMARY KEY (id);


--
-- Name: admin_audit_outbox admin_audit_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_audit_outbox
    ADD CONSTRAINT admin_audit_outbox_pkey PRIMARY KEY (id);


--
-- Name: admin_org_memberships admin_org_memberships_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_org_memberships
    ADD CONSTRAINT admin_org_memberships_pkey PRIMARY KEY (id);


--
-- Name: admin_org_memberships admin_org_memberships_user_id_org_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_org_memberships
    ADD CONSTRAINT admin_org_memberships_user_id_org_id_key UNIQUE (user_id, org_id);


--
-- Name: admin_users admin_users_email_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_users
    ADD CONSTRAINT admin_users_email_key UNIQUE (email);


--
-- Name: admin_users admin_users_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_users
    ADD CONSTRAINT admin_users_pkey PRIMARY KEY (id);


--
-- Name: agent_budgets agent_budgets_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_budgets
    ADD CONSTRAINT agent_budgets_pkey PRIMARY KEY (agent_id);


--
-- Name: agent_keys agent_keys_key_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_keys
    ADD CONSTRAINT agent_keys_key_hash_key UNIQUE (key_hash);


--
-- Name: agent_keys agent_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_keys
    ADD CONSTRAINT agent_keys_pkey PRIMARY KEY (id);


--
-- Name: agent_profiles agent_profiles_org_name; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_profiles
    ADD CONSTRAINT agent_profiles_org_name UNIQUE (org_id, name);


--
-- Name: agent_profiles agent_profiles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_profiles
    ADD CONSTRAINT agent_profiles_pkey PRIMARY KEY (id);


--
-- Name: agent_spend_daily agent_spend_daily_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.agent_spend_daily
    ADD CONSTRAINT agent_spend_daily_pkey PRIMARY KEY (agent_id, day);


--
-- Name: analytics_rollup_hourly analytics_rollup_hourly_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.analytics_rollup_hourly
    ADD CONSTRAINT analytics_rollup_hourly_pkey PRIMARY KEY (home_region, org_id, hour, model_used, endpoint, team_id, agent_id, status_class, cache_type);


--
-- Name: analytics_views analytics_views_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.analytics_views
    ADD CONSTRAINT analytics_views_pkey PRIMARY KEY (id);


--
-- Name: api_key_model_whitelist api_key_model_whitelist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_key_model_whitelist
    ADD CONSTRAINT api_key_model_whitelist_pkey PRIMARY KEY (id);


--
-- Name: api_keys api_keys_key_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_key_hash_key UNIQUE (key_hash);


--
-- Name: api_keys api_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);


--
-- Name: budget_allowances budget_allowances_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.budget_allowances
    ADD CONSTRAINT budget_allowances_key UNIQUE (replica_id, scope_kind, scope_key, period);


--
-- Name: budget_allowances budget_allowances_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.budget_allowances
    ADD CONSTRAINT budget_allowances_pkey PRIMARY KEY (id);


--
-- Name: cache_entries cache_entries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cache_entries
    ADD CONSTRAINT cache_entries_pkey PRIMARY KEY (id);


--
-- Name: carbon_factors carbon_factors_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.carbon_factors
    ADD CONSTRAINT carbon_factors_pkey PRIMARY KEY (id);


--
-- Name: classifier_ab_assignments classifier_ab_assignments_experiment_id_org_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_ab_assignments
    ADD CONSTRAINT classifier_ab_assignments_experiment_id_org_id_key UNIQUE (experiment_id, org_id);


--
-- Name: classifier_ab_assignments classifier_ab_assignments_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_ab_assignments
    ADD CONSTRAINT classifier_ab_assignments_pkey PRIMARY KEY (id);


--
-- Name: classifier_cache classifier_cache_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_cache
    ADD CONSTRAINT classifier_cache_pkey PRIMARY KEY (id);


--
-- Name: classifier_feedback classifier_feedback_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_feedback
    ADD CONSTRAINT classifier_feedback_pkey PRIMARY KEY (id);


--
-- Name: compliance_reports compliance_reports_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.compliance_reports
    ADD CONSTRAINT compliance_reports_pkey PRIMARY KEY (id);


--
-- Name: credit_transactions credit_transactions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credit_transactions
    ADD CONSTRAINT credit_transactions_pkey PRIMARY KEY (id);


--
-- Name: developer_users developer_users_email_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.developer_users
    ADD CONSTRAINT developer_users_email_key UNIQUE (email);


--
-- Name: developer_users developer_users_oidc_subject_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.developer_users
    ADD CONSTRAINT developer_users_oidc_subject_key UNIQUE (oidc_subject);


--
-- Name: developer_users developer_users_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.developer_users
    ADD CONSTRAINT developer_users_pkey PRIMARY KEY (id);


--
-- Name: evalgate_results evalgate_results_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.evalgate_results
    ADD CONSTRAINT evalgate_results_pkey PRIMARY KEY (id);


--
-- Name: event_inbox event_inbox_delivery_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.event_inbox
    ADD CONSTRAINT event_inbox_delivery_key UNIQUE (source, consumer, event_id);


--
-- Name: event_inbox event_inbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.event_inbox
    ADD CONSTRAINT event_inbox_pkey PRIMARY KEY (id);


--
-- Name: jit_access jit_access_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.jit_access
    ADD CONSTRAINT jit_access_pkey PRIMARY KEY (id);


--
-- Name: key_rate_limits key_rate_limits_pk; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.key_rate_limits
    ADD CONSTRAINT key_rate_limits_pk PRIMARY KEY (scope, subject_id);


--
-- Name: label_policies label_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.label_policies
    ADD CONSTRAINT label_policies_pkey PRIMARY KEY (org_id);


--
-- Name: label_rollup_hourly label_rollup_hourly_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.label_rollup_hourly
    ADD CONSTRAINT label_rollup_hourly_pkey PRIMARY KEY (home_region, org_id, hour, key, value);


--
-- Name: license_activation license_activation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_activation
    ADD CONSTRAINT license_activation_pkey PRIMARY KEY (id);


--
-- Name: lineage_outbox lineage_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.lineage_outbox
    ADD CONSTRAINT lineage_outbox_pkey PRIMARY KEY (id);


--
-- Name: lineage_outbox lineage_outbox_request_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.lineage_outbox
    ADD CONSTRAINT lineage_outbox_request_id_key UNIQUE (request_id);


--
-- Name: log_export_watermark log_export_watermark_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.log_export_watermark
    ADD CONSTRAINT log_export_watermark_pkey PRIMARY KEY (id);


--
-- Name: marketplace_listings marketplace_listings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.marketplace_listings
    ADD CONSTRAINT marketplace_listings_pkey PRIMARY KEY (id);


--
-- Name: mcp_server_credentials mcp_server_credentials_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_credentials
    ADD CONSTRAINT mcp_server_credentials_pkey PRIMARY KEY (id);


--
-- Name: mcp_server_grants mcp_server_grants_org_agent_server_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_grants
    ADD CONSTRAINT mcp_server_grants_org_agent_server_unique UNIQUE (org_id, agent_id, server_name);


--
-- Name: mcp_server_grants mcp_server_grants_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_grants
    ADD CONSTRAINT mcp_server_grants_pkey PRIMARY KEY (id);


--
-- Name: mcp_servers mcp_servers_org_name_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_servers
    ADD CONSTRAINT mcp_servers_org_name_unique UNIQUE (org_id, name);


--
-- Name: mcp_servers mcp_servers_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_servers
    ADD CONSTRAINT mcp_servers_pkey PRIMARY KEY (id);


--
-- Name: mcp_user_credentials mcp_user_credentials_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_user_credentials
    ADD CONSTRAINT mcp_user_credentials_pkey PRIMARY KEY (id);


--
-- Name: member_invites member_invites_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invites
    ADD CONSTRAINT member_invites_pkey PRIMARY KEY (id);


--
-- Name: messages messages_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messages
    ADD CONSTRAINT messages_pkey PRIMARY KEY (id);


--
-- Name: model_aliases model_aliases_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.model_aliases
    ADD CONSTRAINT model_aliases_pkey PRIMARY KEY (alias);


--
-- Name: models_pricing models_pricing_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_pricing
    ADD CONSTRAINT models_pricing_pkey PRIMARY KEY (id);


--
-- Name: models_pricing models_pricing_provider_model_effective_from_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_pricing
    ADD CONSTRAINT models_pricing_provider_model_effective_from_key UNIQUE (provider, model, effective_from);


--
-- Name: models_registry models_registry_model_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_registry
    ADD CONSTRAINT models_registry_model_name_key UNIQUE (model_name);


--
-- Name: models_registry models_registry_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.models_registry
    ADD CONSTRAINT models_registry_pkey PRIMARY KEY (id);


--
-- Name: org_caps org_caps_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_caps
    ADD CONSTRAINT org_caps_pkey PRIMARY KEY (org_id);


--
-- Name: org_credits org_credits_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_credits
    ADD CONSTRAINT org_credits_pkey PRIMARY KEY (org_id);


--
-- Name: org_custom_models org_custom_models_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_custom_models
    ADD CONSTRAINT org_custom_models_pkey PRIMARY KEY (id);


--
-- Name: org_home_region org_home_region_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_home_region
    ADD CONSTRAINT org_home_region_pkey PRIMARY KEY (org_id);


--
-- Name: org_lineage_keys org_lineage_keys_org_id_version_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_lineage_keys
    ADD CONSTRAINT org_lineage_keys_org_id_version_key UNIQUE (org_id, version);


--
-- Name: org_lineage_keys org_lineage_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_lineage_keys
    ADD CONSTRAINT org_lineage_keys_pkey PRIMARY KEY (key_id);


--
-- Name: org_onboarding org_onboarding_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_onboarding
    ADD CONSTRAINT org_onboarding_pkey PRIMARY KEY (org_id);


--
-- Name: org_provider_credentials org_provider_credentials_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_provider_credentials
    ADD CONSTRAINT org_provider_credentials_pkey PRIMARY KEY (id);


--
-- Name: org_sovereignty_policy org_sovereignty_policy_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_sovereignty_policy
    ADD CONSTRAINT org_sovereignty_policy_pkey PRIMARY KEY (org_id);


--
-- Name: org_verticals org_verticals_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_verticals
    ADD CONSTRAINT org_verticals_pkey PRIMARY KEY (id);


--
-- Name: organizations organizations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organizations
    ADD CONSTRAINT organizations_pkey PRIMARY KEY (id);


--
-- Name: organizations organizations_slug_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organizations
    ADD CONSTRAINT organizations_slug_key UNIQUE (slug);


--
-- Name: organizations_teams organizations_teams_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organizations_teams
    ADD CONSTRAINT organizations_teams_pkey PRIMARY KEY (id);


--
-- Name: partials partials_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partials
    ADD CONSTRAINT partials_pkey PRIMARY KEY (id);


--
-- Name: partner_api_keys partner_api_keys_key_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partner_api_keys
    ADD CONSTRAINT partner_api_keys_key_hash_key UNIQUE (key_hash);


--
-- Name: partner_api_keys partner_api_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partner_api_keys
    ADD CONSTRAINT partner_api_keys_pkey PRIMARY KEY (id);


--
-- Name: plugins_registry plugins_registry_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.plugins_registry
    ADD CONSTRAINT plugins_registry_pkey PRIMARY KEY (id);


--
-- Name: policy_attachments policy_attachments_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_attachments
    ADD CONSTRAINT policy_attachments_pkey PRIMARY KEY (id);


--
-- Name: policy_decisions policy_decisions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_decisions
    ADD CONSTRAINT policy_decisions_pkey PRIMARY KEY (id);


--
-- Name: policy_packs policy_packs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_packs
    ADD CONSTRAINT policy_packs_pkey PRIMARY KEY (id);


--
-- Name: policy_pipelines policy_pipelines_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_pipelines
    ADD CONSTRAINT policy_pipelines_pkey PRIMARY KEY (id);


--
-- Name: policy_templates policy_templates_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_templates
    ADD CONSTRAINT policy_templates_pkey PRIMARY KEY (id);


--
-- Name: policy_versions policy_versions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_versions
    ADD CONSTRAINT policy_versions_pkey PRIMARY KEY (id);


--
-- Name: prompt_labels prompt_labels_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_labels
    ADD CONSTRAINT prompt_labels_pkey PRIMARY KEY (id);


--
-- Name: prompt_versions prompt_versions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_versions
    ADD CONSTRAINT prompt_versions_pkey PRIMARY KEY (id);


--
-- Name: prompts prompts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompts
    ADD CONSTRAINT prompts_pkey PRIMARY KEY (id);


--
-- Name: provider_jurisdictions provider_jurisdictions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_jurisdictions
    ADD CONSTRAINT provider_jurisdictions_pkey PRIMARY KEY (provider);


--
-- Name: region_daily_rollup region_daily_rollup_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.region_daily_rollup
    ADD CONSTRAINT region_daily_rollup_pkey PRIMARY KEY (region, day, model_used, org_hash_prefix);


--
-- Name: region_rollup_ingest region_rollup_ingest_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.region_rollup_ingest
    ADD CONSTRAINT region_rollup_ingest_pkey PRIMARY KEY (source_region, region, day, model_used, org_hash_prefix);


--
-- Name: request_lineage request_lineage_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_lineage
    ADD CONSTRAINT request_lineage_pkey PRIMARY KEY (id);


--
-- Name: request_logs request_logs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_logs
    ADD CONSTRAINT request_logs_pkey PRIMARY KEY (id);


--
-- Name: reseller_pricing reseller_pricing_org_id_model_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reseller_pricing
    ADD CONSTRAINT reseller_pricing_org_id_model_name_key UNIQUE (org_id, model_name);


--
-- Name: reseller_pricing reseller_pricing_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reseller_pricing
    ADD CONSTRAINT reseller_pricing_pkey PRIMARY KEY (id);


--
-- Name: routing_rules routing_rules_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.routing_rules
    ADD CONSTRAINT routing_rules_pkey PRIMARY KEY (id);


--
-- Name: scim_identities scim_identities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_identities
    ADD CONSTRAINT scim_identities_pkey PRIMARY KEY (id);


--
-- Name: scim_tokens scim_tokens_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_tokens
    ADD CONSTRAINT scim_tokens_pkey PRIMARY KEY (id);


--
-- Name: session_keys session_keys_key_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.session_keys
    ADD CONSTRAINT session_keys_key_hash_key UNIQUE (key_hash);


--
-- Name: session_keys session_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.session_keys
    ADD CONSTRAINT session_keys_pkey PRIMARY KEY (id);


--
-- Name: session_spend session_spend_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.session_spend
    ADD CONSTRAINT session_spend_pkey PRIMARY KEY (session_key_id);


--
-- Name: sessions sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);


--
-- Name: settlement_jobs settlement_jobs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.settlement_jobs
    ADD CONSTRAINT settlement_jobs_pkey PRIMARY KEY (id);


--
-- Name: team_budgets team_budgets_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_budgets
    ADD CONSTRAINT team_budgets_pkey PRIMARY KEY (team_id);


--
-- Name: team_model_whitelist team_model_whitelist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_model_whitelist
    ADD CONSTRAINT team_model_whitelist_pkey PRIMARY KEY (id);


--
-- Name: team_retention_policies team_retention_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_retention_policies
    ADD CONSTRAINT team_retention_policies_pkey PRIMARY KEY (team_id);


--
-- Name: team_spend_monthly team_spend_monthly_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_spend_monthly
    ADD CONSTRAINT team_spend_monthly_pkey PRIMARY KEY (team_id, period);


--
-- Name: telemetry_consent telemetry_consent_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.telemetry_consent
    ADD CONSTRAINT telemetry_consent_pkey PRIMARY KEY (id);


--
-- Name: tool_call_invocations tool_call_invocations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_call_invocations
    ADD CONSTRAINT tool_call_invocations_pkey PRIMARY KEY (id);


--
-- Name: tool_calls tool_calls_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_calls
    ADD CONSTRAINT tool_calls_pkey PRIMARY KEY (id);


--
-- Name: tool_policies tool_policies_org_name_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_policies
    ADD CONSTRAINT tool_policies_org_name_unique UNIQUE (org_id, name);


--
-- Name: tool_policies tool_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_policies
    ADD CONSTRAINT tool_policies_pkey PRIMARY KEY (id);


--
-- Name: webhook_deliveries webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_pkey PRIMARY KEY (id);


--
--
-- Name: principal_delegations principal_delegations_ttl_bound_check; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.principal_delegations
    ADD CONSTRAINT principal_delegations_ttl_bound_check CHECK (expires_at <= created_at + interval '30 days');

--
-- Name: mcp_servers mcp_servers_credential_mode_check; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_servers
    ADD CONSTRAINT mcp_servers_credential_mode_check CHECK ((credential_mode = ANY (ARRAY['auto'::text, 'service'::text, 'delegated'::text])));

--
-- Name: mcp_server_grants mcp_server_grants_actions_valid_check; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_grants
    ADD CONSTRAINT mcp_server_grants_actions_valid_check CHECK (
        jsonb_typeof(allowed_actions) = 'array'::text
        AND allowed_actions <@ '["invoke","list"]'::jsonb
        AND jsonb_array_length(allowed_actions) <= 2
    );

--
-- Name: sessions sessions_org_client_session_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_org_client_session_key UNIQUE (org_id, client_session);

--
-- Name: dimensional_components dimensional_components_csv_external_id_check; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_components
    ADD CONSTRAINT dimensional_components_csv_external_id_check CHECK (csv_external_id IS NULL OR
               (octet_length(tenant_id) BETWEEN 1 AND 128 AND
                octet_length(meter) BETWEEN 1 AND 128 AND
                octet_length(source_kind) BETWEEN 1 AND 128 AND
                octet_length(source_ref) BETWEEN 1 AND 128 AND
                octet_length(csv_external_id) BETWEEN 1 AND 128));

--
-- Name: guard_pack_state guard_pack_active_pin; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.guard_pack_state
    ADD CONSTRAINT guard_pack_active_pin CHECK (
        (active_manifest_sha256 = '' AND (revision = 0 OR active_version = 'core')) OR
        (active_manifest_sha256 ~ '^[0-9a-f]{64}$' AND active_version <> 'core' AND revision > 0)
    );

--
-- Name: guard_pack_state guard_pack_previous_pin; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.guard_pack_state
    ADD CONSTRAINT guard_pack_previous_pin CHECK (
        previous_manifest_sha256 = '' OR
        (previous_manifest_sha256 ~ '^[0-9a-f]{64}$' AND previous_version NOT IN ('', 'core'))
    );

-- Name: webhook_subscriptions webhook_subscriptions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_subscriptions
    ADD CONSTRAINT webhook_subscriptions_pkey PRIMARY KEY (id);


--
-- Name: idx_a2a_agents_org_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_a2a_agents_org_enabled ON public.a2a_agents USING btree (org_id) WHERE enabled;


--
-- Name: idx_ab_assignments_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_ab_assignments_org ON public.ab_assignments USING btree (org_id);


--
-- Name: idx_ab_experiments_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_ab_experiments_enabled ON public.ab_experiments USING btree (enabled) WHERE (enabled = true);


--
-- Name: idx_admin_audit_outbox_due; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_admin_audit_outbox_due ON public.admin_audit_outbox USING btree (next_attempt_at, id);


--
-- Name: idx_admin_org_memberships_user; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_admin_org_memberships_user ON public.admin_org_memberships USING btree (user_id);


--
-- Name: idx_admin_users_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_admin_users_active ON public.admin_users USING btree (active);


--
-- Name: idx_agent_keys_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_agent_keys_expires ON public.agent_keys USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: idx_agent_keys_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_agent_keys_org ON public.agent_keys USING btree (org_id);


--
-- Name: idx_agent_keys_parent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_agent_keys_parent ON public.agent_keys USING btree (parent_id) WHERE (parent_id IS NOT NULL);


--
-- Name: idx_agent_profiles_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_agent_profiles_org ON public.agent_profiles USING btree (org_id);


--
-- Name: idx_analytics_rollup_hourly_org_hour; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_analytics_rollup_hourly_org_hour ON public.analytics_rollup_hourly USING btree (org_id, hour);


--
-- Name: idx_analytics_views_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_analytics_views_org ON public.analytics_views USING btree (org_id, shared);


--
-- Name: idx_api_keys_team; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_api_keys_team ON public.api_keys USING btree (team_id);


--
-- Name: idx_api_keys_user_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_api_keys_user_id ON public.api_keys USING btree (user_id) WHERE (user_id IS NOT NULL);


--
-- Name: idx_audit_logs_admin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_logs_admin ON public.admin_audit_logs USING btree (admin_id);


--
-- Name: idx_audit_logs_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_logs_created ON public.admin_audit_logs USING btree (created_at DESC);


--
-- Name: idx_audit_logs_resource; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_audit_logs_resource ON public.admin_audit_logs USING btree (resource, admin_id);


--
-- Name: idx_audit_seq; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_audit_seq ON public.admin_audit_logs USING btree (seq);


--
-- Name: idx_budget_allowances_lease; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_budget_allowances_lease ON public.budget_allowances USING btree (lease_until) WHERE (status = ANY (ARRAY['active'::text, 'expired'::text]));


--
-- Name: idx_budget_allowances_scope; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_budget_allowances_scope ON public.budget_allowances USING btree (scope_kind, scope_key, period) WHERE (status <> 'released'::text);


--
-- Name: idx_cache_embedding_hnsw; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cache_embedding_hnsw ON public.cache_entries USING hnsw (embedding public.vector_cosine_ops) WITH (m='16', ef_construction='64');


--
-- Name: idx_cache_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cache_expires ON public.cache_entries USING btree (expires_at);


--
-- Name: idx_cache_org_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cache_org_created ON public.cache_entries USING btree (org_id, created_at DESC);


--
-- Name: idx_carbon_model_provider; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_carbon_model_provider ON public.carbon_factors USING btree (model_name, provider);


--
-- Name: idx_carbon_provider; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_carbon_provider ON public.carbon_factors USING btree (provider);


--
-- Name: idx_cba_experiment; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cba_experiment ON public.classifier_ab_assignments USING btree (experiment_id);


--
-- Name: idx_cba_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cba_org ON public.classifier_ab_assignments USING btree (org_id);


--
-- Name: idx_cc_embedding; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cc_embedding ON public.classifier_cache USING hnsw (embedding public.vector_cosine_ops) WITH (m='16', ef_construction='64');


--
-- Name: idx_cc_org_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cc_org_hash ON public.classifier_cache USING btree (org_id, prompt_hash);


--
-- Name: idx_cf_action; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cf_action ON public.classifier_feedback USING btree (action, created_at DESC);


--
-- Name: idx_cf_org_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_cf_org_hash ON public.classifier_feedback USING btree (org_id, prompt_hash);


--
-- Name: idx_compliance_expires; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_compliance_expires ON public.compliance_reports USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: idx_compliance_org_vertical; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_compliance_org_vertical ON public.compliance_reports USING btree (org_id, vertical);


--
-- Name: idx_compliance_sha256; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_compliance_sha256 ON public.compliance_reports USING btree (sha256_hash);


--
-- Name: idx_credit_transactions_org_id_created_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_transactions_org_id_created_at ON public.credit_transactions USING btree (org_id, created_at DESC);


--
-- Name: idx_credit_transactions_type; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_credit_transactions_type ON public.credit_transactions USING btree (type) WHERE (type = 'usage'::text);


--
-- Name: idx_eg_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_eg_org ON public.evalgate_results USING btree (org_id, created_at DESC);


--
-- Name: idx_eg_upgrade; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_eg_upgrade ON public.evalgate_results USING btree (should_upgrade, created_at DESC);


--
-- Name: idx_event_inbox_created_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_event_inbox_created_at ON public.event_inbox USING btree (created_at);


--
-- Name: idx_jit_admin_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_jit_admin_status ON public.jit_access USING btree (admin_id, status);


--
-- Name: idx_label_rollup_hourly_org_hour; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_label_rollup_hourly_org_hour ON public.label_rollup_hourly USING btree (org_id, hour);


--
-- Name: idx_label_rollup_hourly_org_key_hour; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_label_rollup_hourly_org_key_hour ON public.label_rollup_hourly USING btree (org_id, key, hour);


--
-- Name: idx_lineage_keys_org_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_lineage_keys_org_active ON public.org_lineage_keys USING btree (org_id) WHERE (revoked_at IS NULL);


--
-- Name: idx_lineage_origin_country; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_lineage_origin_country ON public.request_lineage USING btree (model_origin_country);


--
-- Name: idx_lineage_outbox_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_lineage_outbox_pending ON public.lineage_outbox USING btree (id) WHERE (relayed_at IS NULL);


--
-- Name: idx_logs_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_logs_created ON public.request_logs USING btree (created_at);


--
-- Name: idx_logs_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_logs_org ON public.request_logs USING btree (org_id);


--
-- Name: idx_logs_request_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_logs_request_id ON public.request_logs USING btree (request_id) WHERE (request_id IS NOT NULL);


--
-- Name: idx_logs_session; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_logs_session ON public.request_logs USING btree (session_id);


--
-- Name: idx_marketplace_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_marketplace_org ON public.marketplace_listings USING btree (org_id);


--
-- Name: idx_mcp_server_grants_org_agent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_server_grants_org_agent ON public.mcp_server_grants USING btree (org_id, agent_id) WHERE enabled;


--
-- Name: idx_mcp_server_grants_org_server; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_server_grants_org_server ON public.mcp_server_grants USING btree (org_id, server_name) WHERE enabled;


--
-- Name: idx_mcp_servers_org_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_servers_org_enabled ON public.mcp_servers USING btree (org_id) WHERE enabled;


--
-- Name: idx_mcp_user_credentials_flow_state; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_user_credentials_flow_state ON public.mcp_user_credentials USING btree (org_id, flow_state) WHERE (status = 'pending'::text);


--
-- Name: idx_mcp_user_credentials_org_live; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_user_credentials_org_live ON public.mcp_user_credentials USING btree (org_id) WHERE (status <> 'orphaned'::text);


--
-- Name: idx_member_invites_org_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_member_invites_org_pending ON public.member_invites USING btree (org_id, created_at DESC) WHERE (accepted_at IS NULL);


--
-- Name: idx_messages_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_messages_created ON public.messages USING btree (created_at);


--
-- Name: idx_messages_home_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_messages_home_region ON public.messages USING btree (home_region);


--
-- Name: idx_messages_session; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_messages_session ON public.messages USING btree (session_id);


--
-- Name: idx_models_country; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_models_country ON public.models_registry USING btree (country) WHERE (enabled = true);


--
-- Name: idx_models_enabled_tier; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_models_enabled_tier ON public.models_registry USING btree (enabled, tier);


--
-- Name: idx_models_provider; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_models_provider ON public.models_registry USING btree (provider);


--
-- Name: idx_models_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_models_region ON public.models_registry USING btree (region) WHERE (enabled = true);


--
-- Name: idx_models_sovereignty; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_models_sovereignty ON public.models_registry USING btree (sovereignty_tier) WHERE (enabled = true);


--
-- Name: idx_org_credits_balance; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_credits_balance ON public.org_credits USING btree (balance_cents) WHERE (balance_cents <= 0);


--
-- Name: idx_org_custom_models_org_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_custom_models_org_enabled ON public.org_custom_models USING btree (org_id) WHERE (enabled = true);


--
-- Name: idx_org_home_region_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_home_region_region ON public.org_home_region USING btree (home_region);


--
-- Name: idx_org_provider_credentials_resolve; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_provider_credentials_resolve ON public.org_provider_credentials USING btree (org_id, provider) WHERE (enabled = true);


--
-- Name: idx_org_team_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_team_org ON public.organizations_teams USING btree (org_id);


--
-- Name: idx_org_team_parent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_team_parent ON public.organizations_teams USING btree (parent_team_id);


--
-- Name: idx_org_team_slug; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_org_team_slug ON public.organizations_teams USING btree (org_id, slug);


--
-- Name: idx_org_vertical_active; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_org_vertical_active ON public.org_verticals USING btree (org_id, vertical) WHERE (enabled = true);


--
-- Name: idx_org_vertical_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_vertical_org ON public.org_verticals USING btree (org_id);


--
-- Name: idx_partner_key_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_partner_key_hash ON public.partner_api_keys USING btree (key_hash) WHERE (enabled = true);


--
-- Name: idx_partner_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_partner_org ON public.partner_api_keys USING btree (org_id);


--
-- Name: idx_plugins_kind; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_plugins_kind ON public.plugins_registry USING btree (kind) WHERE (enabled = true);


--
-- Name: idx_policy_attachments_policy; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_attachments_policy ON public.policy_attachments USING btree (policy_id, priority);


--
-- Name: idx_policy_decisions_org_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_decisions_org_created ON public.policy_decisions USING btree (org_id, created_at DESC);


--
-- Name: idx_policy_decisions_request; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_decisions_request ON public.policy_decisions USING btree (request_id);


--
-- Name: idx_policy_packs_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_packs_org ON public.policy_packs USING btree (org_id) WHERE (enabled = true);


--
-- Name: idx_policy_templates_created_by; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_templates_created_by ON public.policy_templates USING btree (created_by);


--
-- Name: idx_policy_templates_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_templates_region ON public.policy_templates USING btree (region, pack_id);


--
-- Name: idx_policy_templates_visible; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_templates_visible ON public.policy_templates USING btree (visible) WHERE (visible = true);


--
-- Name: idx_policy_versions_policy; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_policy_versions_policy ON public.policy_versions USING btree (policy_id, version DESC);


--
-- Name: idx_prompt_versions_prompt; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_prompt_versions_prompt ON public.prompt_versions USING btree (prompt_id, version DESC);


--
-- Name: idx_request_lineage_org_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_lineage_org_hash ON public.request_lineage USING btree (org_id, record_hash);


--
-- Name: idx_request_lineage_org_ts; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_lineage_org_ts ON public.request_lineage USING btree (org_id, ts DESC);


--
-- Name: idx_request_lineage_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_lineage_region ON public.request_lineage USING btree (org_id, inference_region, ts DESC);


--
-- Name: idx_request_lineage_req; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_request_lineage_req ON public.request_lineage USING btree (request_id);


--
-- Name: idx_request_logs_ab; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_ab ON public.request_logs USING btree (org_id, ab_group, created_at DESC);


--
-- Name: idx_request_logs_agent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_agent ON public.request_logs USING btree (agent_id);


--
-- Name: idx_request_logs_api_key; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_api_key ON public.request_logs USING btree (api_key_id, created_at DESC) WHERE (api_key_id IS NOT NULL);


--
-- Name: idx_request_logs_cache; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_cache ON public.request_logs USING btree (org_id, cache_hit_type, created_at DESC);


--
-- Name: idx_request_logs_classifier; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_classifier ON public.request_logs USING btree (org_id, classifier_class, created_at DESC);


--
-- Name: idx_request_logs_created_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_created_at ON public.request_logs USING btree (created_at);


--
-- Name: idx_request_logs_home_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_home_region ON public.request_logs USING btree (home_region);


--
-- Name: idx_request_logs_labels; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_labels ON public.request_logs USING gin (labels jsonb_path_ops);


--
-- Name: idx_request_logs_org_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_org_created ON public.request_logs USING btree (org_id, created_at DESC);


--
-- Name: idx_request_logs_org_user; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_org_user ON public.request_logs USING btree (org_id, user_id) WHERE (user_id IS NOT NULL);


--
-- Name: idx_request_logs_session_key; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_session_key ON public.request_logs USING btree (session_key_id) WHERE (session_key_id IS NOT NULL);


--
-- Name: idx_request_logs_task; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_task ON public.request_logs USING btree (task_id);


--
-- Name: idx_request_logs_team_period; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_logs_team_period ON public.request_logs USING btree (team_id, created_at);


--
-- Name: idx_reseller_pricing_org_model; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_reseller_pricing_org_model ON public.reseller_pricing USING btree (org_id, model_name) WHERE (active = true);


--
-- Name: idx_rules_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_rules_org ON public.routing_rules USING btree (org_id, priority DESC);


--
-- Name: idx_scim_identities_org_admin_user; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_scim_identities_org_admin_user ON public.scim_identities USING btree (org_id, admin_user_id);


--
-- Name: idx_scim_tokens_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_scim_tokens_org ON public.scim_tokens USING btree (org_id);


--
-- Name: idx_session_keys_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_session_keys_org ON public.session_keys USING btree (org_id, created_at DESC);


--
-- Name: idx_session_keys_parent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_session_keys_parent ON public.session_keys USING btree (parent_api_key_id, created_at DESC);


--
-- Name: idx_sessions_home_region; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_sessions_home_region ON public.sessions USING btree (home_region);


--
-- Name: idx_settlement_jobs_allowance; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_settlement_jobs_allowance ON public.settlement_jobs USING btree (allowance_id) WHERE (allowance_id IS NOT NULL);


--
-- Name: idx_settlement_jobs_attention; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_settlement_jobs_attention ON public.settlement_jobs USING btree (updated_at) WHERE (status = 'requires_attention'::text);


--
-- Name: idx_settlement_jobs_lease; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_settlement_jobs_lease ON public.settlement_jobs USING btree (lease_until) WHERE (status = 'processing'::text);


--
-- Name: idx_settlement_jobs_ready; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_settlement_jobs_ready ON public.settlement_jobs USING btree (next_attempt_at) WHERE (status = ANY (ARRAY['pending'::text, 'retry'::text]));

CREATE INDEX idx_settlement_jobs_pending_price ON public.settlement_jobs USING btree (created_at) WHERE (status = 'pending_price'::text);


--
-- Name: idx_settlement_jobs_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_settlement_jobs_status ON public.settlement_jobs USING btree (status, created_at);


--
-- Name: idx_team_whitelist_model; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_team_whitelist_model ON public.team_model_whitelist USING btree (team_id, model_name);


--
-- Name: idx_team_whitelist_team; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_team_whitelist_team ON public.team_model_whitelist USING btree (team_id);


--
-- Name: idx_tool_call_invocations_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_call_invocations_org ON public.tool_call_invocations USING btree (org_id, tool_name);


--
-- Name: idx_tool_call_invocations_request; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_call_invocations_request ON public.tool_call_invocations USING btree (request_id);


--
-- Name: idx_tool_calls_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_calls_created ON public.tool_calls USING btree (created_at);


--
-- Name: idx_tool_calls_org_tool; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_calls_org_tool ON public.tool_calls USING btree (org_id, tool_name);


--
-- Name: idx_tool_calls_request; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_calls_request ON public.tool_calls USING btree (request_id);


--
-- Name: idx_tool_policies_org_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_tool_policies_org_enabled ON public.tool_policies USING btree (org_id) WHERE enabled;


--
-- Name: idx_webhook_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_org ON public.webhook_subscriptions USING btree (org_id) WHERE (enabled = true);


--
-- Name: idx_webhook_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_webhook_pending ON public.webhook_deliveries USING btree (next_retry_at) WHERE (status = 'pending'::text);


--
-- Name: idx_whitelist_key; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_whitelist_key ON public.api_key_model_whitelist USING btree (api_key_id);


--
-- Name: idx_whitelist_key_model; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_whitelist_key_model ON public.api_key_model_whitelist USING btree (api_key_id, model_name);


--
-- Name: uniq_reseller_pricing_org_model; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_reseller_pricing_org_model ON public.reseller_pricing USING btree (org_id, model_name) WHERE (active = true);


--
-- Name: uniq_reseller_pricing_org_nodel; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_reseller_pricing_org_nodel ON public.reseller_pricing USING btree (org_id) WHERE ((model_name IS NULL) AND (active = true));


--
-- Name: uq_cache_exact; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uq_cache_exact ON public.cache_entries USING btree (org_id, model_tier, prompt_hash, model_version);


--
-- Name: ux_mcp_server_credentials_server; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_mcp_server_credentials_server ON public.mcp_server_credentials USING btree (server_id);


--
-- Name: ux_mcp_user_credentials_server_agent; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_mcp_user_credentials_server_agent ON public.mcp_user_credentials USING btree (server_id, agent_key_id);


--
-- Name: ux_member_invites_org_email_active; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_member_invites_org_email_active ON public.member_invites USING btree (org_id, email) WHERE (accepted_at IS NULL);


--
-- Name: ux_member_invites_token_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_member_invites_token_hash ON public.member_invites USING btree (token_hash);


--
-- Name: ux_org_custom_models_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_org_custom_models_org_name ON public.org_custom_models USING btree (org_id, model_name);


--
-- Name: ux_org_provider_credentials_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_org_provider_credentials_org_name ON public.org_provider_credentials USING btree (org_id, name);


--
-- Name: ux_partials_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_partials_org_name ON public.partials USING btree (org_id, name);


--
-- Name: ux_policy_packs_org_region; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_policy_packs_org_region ON public.policy_packs USING btree (org_id, region) WHERE (enabled = true);


--
-- Name: ux_policy_pipelines_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_policy_pipelines_org_name ON public.policy_pipelines USING btree (org_id, name);


--
-- Name: ux_policy_versions_policy_version; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_policy_versions_policy_version ON public.policy_versions USING btree (policy_id, version);


--
-- Name: ux_prompt_labels_prompt_label; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_prompt_labels_prompt_label ON public.prompt_labels USING btree (prompt_id, label);


--
-- Name: ux_prompt_versions_prompt_version; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_prompt_versions_prompt_version ON public.prompt_versions USING btree (prompt_id, version);


--
-- Name: ux_prompts_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_prompts_org_name ON public.prompts USING btree (org_id, name);


--
-- Name: ux_scim_identities_org_external_id; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_scim_identities_org_external_id ON public.scim_identities USING btree (org_id, external_id) WHERE (external_id <> ''::text);


--
-- Name: ux_scim_identities_org_user_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_scim_identities_org_user_name ON public.scim_identities USING btree (org_id, user_name);


--
-- Name: ux_scim_identities_scim_user_id; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_scim_identities_scim_user_id ON public.scim_identities USING btree (scim_user_id);


--
-- Name: ux_scim_tokens_token_hash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_scim_tokens_token_hash ON public.scim_tokens USING btree (token_hash);


--
--
-- Name: ux_canary_rollouts_org_name; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_canary_rollouts_org_name ON public.canary_rollouts USING btree (org_id, name);

--
-- Name: ux_canary_rollout_versions_rollout_version; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_canary_rollout_versions_rollout_version ON public.canary_rollout_versions USING btree (rollout_id, version);

--
-- Name: idx_org_credential_pool_state_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_org_credential_pool_state_org ON public.org_credential_pool_state USING btree (org_id);

--
-- Name: batch_files_org_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX batch_files_org_idx ON public.batch_files USING btree (org_id, created_at);

--
-- Name: batch_files_retention_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX batch_files_retention_idx ON public.batch_files USING btree (expires_at);

--
-- Name: batch_jobs_org_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX batch_jobs_org_idx ON public.batch_jobs USING btree (org_id, created_at);

--
-- Name: batch_jobs_claim_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX batch_jobs_claim_idx ON public.batch_jobs USING btree (status, next_attempt_at);

--
-- Name: batch_jobs_retention_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX batch_jobs_retention_idx ON public.batch_jobs USING btree (expires_at);

--
-- Name: request_payload_grants_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX request_payload_grants_active_idx
    ON request_payload_grants (grantee, org_id, expires_at)
    WHERE revoked_at IS NULL AND consumed_at IS NULL;

--
-- Name: idx_sso_group_role_rules_org; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_sso_group_role_rules_org ON sso_group_role_rules (org_id);

--
-- Name: principal_delegations_subject_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX principal_delegations_subject_idx
    ON principal_delegations (org_id, subject_id, expires_at)
    WHERE revoked_at IS NULL;

--
-- Name: approval_operations_operation_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX approval_operations_operation_id_idx
    ON approval_operations (operation_id);

--
-- Name: approval_operations_pending_expiry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX approval_operations_pending_expiry_idx
    ON approval_operations (expires_at)
    WHERE state = 'pending';

--
-- Name: idx_inventory_assets_live; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_inventory_assets_live ON public.inventory_assets (org_id, kind, last_seen DESC) WHERE NOT tombstone;

--
-- Name: idx_fleet_installations_org_state; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_fleet_installations_org_state ON fleet_installations (org_id, state, deployment_id);

--
-- Name: security_inbox_org_last_seen_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX security_inbox_org_last_seen_id_idx ON public.security_inbox USING btree (org_id, last_seen DESC, id);

--
-- Name: uniq_request_admissions_invocation_org; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_request_admissions_invocation_org
    ON public.request_admissions (invocation_id, org_id);

--
-- Name: idx_request_admissions_open; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_admissions_open
    ON public.request_admissions (admitted_at)
    WHERE state = 'admitted';

--
-- Name: idx_request_admissions_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_request_admissions_pending
    ON public.request_admissions (invocation_id)
    WHERE state IN ('admitted', 'unresolved');

--
-- Name: uniq_request_logs_invocation; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_request_logs_invocation
    ON public.request_logs (invocation_id)
    WHERE invocation_id IS NOT NULL;

--
-- Name: uniq_settlement_jobs_invocation; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_settlement_jobs_invocation
    ON public.settlement_jobs (org_id, invocation_id, charge_kind)
    WHERE invocation_id IS NOT NULL;

--
-- Name: uniq_settlement_jobs_request_legacy; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_settlement_jobs_request_legacy
    ON public.settlement_jobs (org_id, request_id, charge_kind)
    WHERE invocation_id IS NULL;

--
-- Name: uniq_credit_transactions_usage_legacy; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_credit_transactions_usage_legacy
    ON public.credit_transactions (request_id)
    WHERE ((request_id IS NOT NULL) AND (invocation_id IS NULL) AND (type = 'usage'::text));

--
-- Name: uniq_credit_transactions_invocation; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_credit_transactions_invocation
    ON public.credit_transactions (invocation_id)
    WHERE ((invocation_id IS NOT NULL) AND (type = 'usage'::text));

--
-- Name: uniq_tool_calls_invocation; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_tool_calls_invocation
    ON public.tool_calls (org_id, request_id, invocation_id, tool_name)
    WHERE invocation_id IS NOT NULL;

--
-- Name: uniq_tool_call_invocations_occurrence; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uniq_tool_call_invocations_occurrence
    ON public.tool_call_invocations (org_id, request_id, invocation_id, seq)
    WHERE invocation_id IS NOT NULL;

--
-- Name: idx_dimensional_components_org_request; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dimensional_components_org_request
    ON public.dimensional_components USING btree (org_id, request_id);

--
-- Name: idx_dimensional_components_lineage; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dimensional_components_lineage
    ON public.dimensional_components USING btree (org_id, tenant_id, component_id);

--
-- Name: ux_dimensional_components_csv_identity; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX ux_dimensional_components_csv_identity
    ON public.dimensional_components
       (org_id, tenant_id, meter, source_kind, source_ref, csv_external_id)
    WHERE csv_external_id IS NOT NULL;

--
-- Name: request_logs_attempt_parent; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX request_logs_attempt_parent ON public.request_logs (id, org_id, invocation_id);

--
-- Name: idx_dimensional_report_window; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dimensional_report_window ON public.dimensional_components
    (org_id, tenant_id, meter, event_time_unix_i, event_time_nanos);

--
-- Name: idx_dimensional_report_successor; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dimensional_report_successor ON public.dimensional_components
    (org_id, tenant_id, corrects_event_id, corrects_component_id)
    WHERE corrects_event_id IS NOT NULL;

--
-- Name: idx_dimensional_report_request; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dimensional_report_request ON public.request_logs (org_id, request_id, home_region)
    WHERE request_id IS NOT NULL AND COALESCE(ab_group, '') <> 'shadow';

-- Name: admin_audit_logs set_admin_audit_logs_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_admin_audit_logs_updated_at BEFORE UPDATE ON public.admin_audit_logs FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: api_key_model_whitelist set_api_key_model_whitelist_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_api_key_model_whitelist_updated_at BEFORE UPDATE ON public.api_key_model_whitelist FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: api_keys set_api_keys_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_api_keys_updated_at BEFORE UPDATE ON public.api_keys FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: mcp_server_credentials set_mcp_server_credentials_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_mcp_server_credentials_updated_at BEFORE UPDATE ON public.mcp_server_credentials FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: mcp_user_credentials set_mcp_user_credentials_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_mcp_user_credentials_updated_at BEFORE UPDATE ON public.mcp_user_credentials FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: member_invites set_member_invites_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_member_invites_updated_at BEFORE UPDATE ON public.member_invites FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: messages set_messages_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_messages_updated_at BEFORE UPDATE ON public.messages FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: models_registry set_models_registry_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_models_registry_updated_at BEFORE UPDATE ON public.models_registry FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: org_custom_models set_org_custom_models_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_org_custom_models_updated_at BEFORE UPDATE ON public.org_custom_models FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: org_onboarding set_org_onboarding_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_org_onboarding_updated_at BEFORE UPDATE ON public.org_onboarding FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: org_provider_credentials set_org_provider_credentials_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_org_provider_credentials_updated_at BEFORE UPDATE ON public.org_provider_credentials FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: organizations set_organizations_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_organizations_updated_at BEFORE UPDATE ON public.organizations FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: partials set_partials_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_partials_updated_at BEFORE UPDATE ON public.partials FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: policy_pipelines set_policy_pipelines_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_policy_pipelines_updated_at BEFORE UPDATE ON public.policy_pipelines FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: prompt_labels set_prompt_labels_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_prompt_labels_updated_at BEFORE UPDATE ON public.prompt_labels FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: prompts set_prompts_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_prompts_updated_at BEFORE UPDATE ON public.prompts FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: request_logs set_request_logs_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_request_logs_updated_at BEFORE UPDATE ON public.request_logs FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: routing_rules set_routing_rules_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_routing_rules_updated_at BEFORE UPDATE ON public.routing_rules FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: scim_identities set_scim_identities_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_scim_identities_updated_at BEFORE UPDATE ON public.scim_identities FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: scim_tokens set_scim_tokens_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_scim_tokens_updated_at BEFORE UPDATE ON public.scim_tokens FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: team_model_whitelist set_team_model_whitelist_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_team_model_whitelist_updated_at BEFORE UPDATE ON public.team_model_whitelist FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();


--
-- Name: models_registry trg_bump_cache_version; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER trg_bump_cache_version AFTER UPDATE OF version ON public.models_registry FOR EACH ROW WHEN ((old.version IS DISTINCT FROM new.version)) EXECUTE FUNCTION public.bump_cache_version_on_model_update();


--
-- Name: request_lineage trg_lineage_no_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER trg_lineage_no_delete BEFORE DELETE ON public.request_lineage FOR EACH STATEMENT EXECUTE FUNCTION public.block_lineage_mutation();


--
-- Name: request_lineage trg_lineage_no_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER trg_lineage_no_update BEFORE UPDATE ON public.request_lineage FOR EACH STATEMENT EXECUTE FUNCTION public.block_lineage_mutation();


--
--
-- Name: canary_rollouts set_canary_rollouts_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_canary_rollouts_updated_at BEFORE UPDATE ON public.canary_rollouts FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();

--
-- Name: org_credential_pool_state set_org_credential_pool_state_updated_at; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER set_org_credential_pool_state_updated_at BEFORE UPDATE ON public.org_credential_pool_state FOR EACH ROW EXECUTE FUNCTION public.set_updated_at();

--
-- Name: org_custom_models org_chat_verification_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER org_chat_verification_guard BEFORE UPDATE ON public.org_custom_models
    FOR EACH ROW EXECUTE FUNCTION public.invalidate_chat_verification();

--
-- Name: guard_pack_state guard_pack_revision_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER guard_pack_revision_change BEFORE UPDATE ON guard_pack_state
    FOR EACH ROW EXECUTE FUNCTION guard_pack_check_revision();

--
-- Name: request_attempts request_attempt_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER request_attempt_immutable BEFORE INSERT OR UPDATE OR DELETE ON public.request_attempts
    FOR EACH ROW EXECUTE FUNCTION public.request_attempt_immutable();

--
-- Name: request_attempt_sets request_attempt_set_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER request_attempt_set_immutable BEFORE UPDATE OR DELETE ON public.request_attempt_sets
    FOR EACH ROW EXECUTE FUNCTION public.request_attempt_immutable();

--
-- Name: dimensional_methods dimensional_method_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER dimensional_method_immutable BEFORE UPDATE OR DELETE ON public.dimensional_methods
    FOR EACH ROW EXECUTE FUNCTION public.protect_dimensional_method();

--
-- Name: eco_units eco_unit_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER eco_unit_immutable BEFORE UPDATE OR DELETE ON public.eco_units
    FOR EACH ROW EXECUTE FUNCTION public.protect_eco_unit();

--
-- Name: carbon_credit_certificates carbon_credit_certificate_kept; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER carbon_credit_certificate_kept BEFORE DELETE ON public.carbon_credit_certificates
    FOR EACH ROW EXECUTE FUNCTION public.protect_carbon_credit_certificate();

--
-- Name: a2a_agents a2a_agents_org_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.a2a_agents
    ADD CONSTRAINT a2a_agents_org_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: ab_assignments ab_assignments_experiment_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_assignments
    ADD CONSTRAINT ab_assignments_experiment_id_fkey FOREIGN KEY (experiment_id) REFERENCES public.ab_experiments(id) ON DELETE CASCADE;

--
-- Name: ab_assignments ab_assignments_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_assignments
    ADD CONSTRAINT ab_assignments_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: ab_experiments ab_experiments_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ab_experiments
    ADD CONSTRAINT ab_experiments_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: admin_org_memberships admin_org_memberships_org_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_org_memberships
    ADD CONSTRAINT admin_org_memberships_org_fk FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: admin_org_memberships admin_org_memberships_user_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.admin_org_memberships
    ADD CONSTRAINT admin_org_memberships_user_fk FOREIGN KEY (user_id) REFERENCES public.admin_users(id) ON DELETE CASCADE;

--
-- Name: analytics_views analytics_views_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.analytics_views
    ADD CONSTRAINT analytics_views_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: api_key_model_whitelist api_key_model_whitelist_api_key_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_key_model_whitelist
    ADD CONSTRAINT api_key_model_whitelist_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES public.api_keys(id) ON DELETE CASCADE;

--
-- Name: api_keys api_keys_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: api_keys api_keys_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id);

--
-- Name: api_keys api_keys_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.developer_users(id) ON DELETE SET NULL;

--
-- Name: approval_operations approval_operations_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.approval_operations
    ADD CONSTRAINT approval_operations_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: batch_lines batch_lines_batch_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.batch_lines
    ADD CONSTRAINT batch_lines_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES public.batch_jobs(id) ON DELETE CASCADE;

--
-- Name: canary_rollout_versions canary_rollout_versions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.canary_rollout_versions
    ADD CONSTRAINT canary_rollout_versions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: canary_rollout_versions canary_rollout_versions_rollout_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.canary_rollout_versions
    ADD CONSTRAINT canary_rollout_versions_rollout_id_fkey FOREIGN KEY (rollout_id) REFERENCES public.canary_rollouts(id) ON DELETE CASCADE;

--
-- Name: canary_rollouts canary_rollouts_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.canary_rollouts
    ADD CONSTRAINT canary_rollouts_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: carbon_credit_certificates carbon_credit_certificates_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.carbon_credit_certificates
    ADD CONSTRAINT carbon_credit_certificates_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: classifier_ab_assignments classifier_ab_assignments_experiment_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classifier_ab_assignments
    ADD CONSTRAINT classifier_ab_assignments_experiment_id_fkey FOREIGN KEY (experiment_id) REFERENCES public.ab_experiments(id) ON DELETE CASCADE;

--
-- Name: developer_users developer_users_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.developer_users
    ADD CONSTRAINT developer_users_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: developer_users developer_users_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.developer_users
    ADD CONSTRAINT developer_users_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id);

--
-- Name: dimensional_components dimensional_components_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_components
    ADD CONSTRAINT dimensional_components_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: dimensional_meters dimensional_meters_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_meters
    ADD CONSTRAINT dimensional_meters_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: dimensional_methods dimensional_methods_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_methods
    ADD CONSTRAINT dimensional_methods_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: dimensional_reports dimensional_reports_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_reports
    ADD CONSTRAINT dimensional_reports_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: dimensional_reports dimensional_reports_owner_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.dimensional_reports
    ADD CONSTRAINT dimensional_reports_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES public.admin_users(id) ON DELETE CASCADE;

--
-- Name: eco_units eco_units_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.eco_units
    ADD CONSTRAINT eco_units_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: label_policies label_policies_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.label_policies
    ADD CONSTRAINT label_policies_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: marketplace_listings marketplace_listings_plugin_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.marketplace_listings
    ADD CONSTRAINT marketplace_listings_plugin_id_fkey FOREIGN KEY (plugin_id) REFERENCES public.plugins_registry(id) ON DELETE CASCADE;

--
-- Name: mcp_server_credentials mcp_server_credentials_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_credentials
    ADD CONSTRAINT mcp_server_credentials_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: mcp_server_credentials mcp_server_credentials_server_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_credentials
    ADD CONSTRAINT mcp_server_credentials_server_id_fkey FOREIGN KEY (server_id) REFERENCES public.mcp_servers(id) ON DELETE CASCADE;

--
-- Name: mcp_server_grants mcp_server_grants_agent_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_grants
    ADD CONSTRAINT mcp_server_grants_agent_fkey FOREIGN KEY (agent_id) REFERENCES public.agent_keys(id) ON DELETE CASCADE;

--
-- Name: mcp_server_grants mcp_server_grants_org_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_grants
    ADD CONSTRAINT mcp_server_grants_org_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: mcp_servers mcp_servers_org_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_servers
    ADD CONSTRAINT mcp_servers_org_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: mcp_user_credentials mcp_user_credentials_agent_key_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_user_credentials
    ADD CONSTRAINT mcp_user_credentials_agent_key_id_fkey FOREIGN KEY (agent_key_id) REFERENCES public.agent_keys(id) ON DELETE CASCADE;

--
-- Name: mcp_user_credentials mcp_user_credentials_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_user_credentials
    ADD CONSTRAINT mcp_user_credentials_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: mcp_user_credentials mcp_user_credentials_server_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_user_credentials
    ADD CONSTRAINT mcp_user_credentials_server_id_fkey FOREIGN KEY (server_id) REFERENCES public.mcp_servers(id) ON DELETE CASCADE;

--
-- Name: member_invites member_invites_created_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invites
    ADD CONSTRAINT member_invites_created_by_fkey FOREIGN KEY (created_by) REFERENCES public.admin_users(id) ON DELETE CASCADE;

--
-- Name: member_invites member_invites_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.member_invites
    ADD CONSTRAINT member_invites_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: messages messages_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messages
    ADD CONSTRAINT messages_session_id_fkey FOREIGN KEY (session_id) REFERENCES public.sessions(id) ON DELETE CASCADE;

--
-- Name: model_aliases model_aliases_target_model_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.model_aliases
    ADD CONSTRAINT model_aliases_target_model_fkey FOREIGN KEY (target_model) REFERENCES public.models_registry(model_name);

--
-- Name: org_caps org_caps_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_caps
    ADD CONSTRAINT org_caps_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: org_credential_pool_state org_credential_pool_state_credential_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_credential_pool_state
    ADD CONSTRAINT org_credential_pool_state_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.org_provider_credentials(id) ON DELETE CASCADE;

--
-- Name: org_credential_pool_state org_credential_pool_state_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_credential_pool_state
    ADD CONSTRAINT org_credential_pool_state_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: org_custom_models org_custom_models_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_custom_models
    ADD CONSTRAINT org_custom_models_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: org_onboarding org_onboarding_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_onboarding
    ADD CONSTRAINT org_onboarding_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: org_provider_credentials org_provider_credentials_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.org_provider_credentials
    ADD CONSTRAINT org_provider_credentials_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: organizations_teams organizations_teams_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organizations_teams
    ADD CONSTRAINT organizations_teams_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: organizations_teams organizations_teams_parent_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organizations_teams
    ADD CONSTRAINT organizations_teams_parent_team_id_fkey FOREIGN KEY (parent_team_id) REFERENCES public.organizations_teams(id) ON DELETE CASCADE;

--
-- Name: partial_versions partial_versions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partial_versions
    ADD CONSTRAINT partial_versions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: partial_versions partial_versions_partial_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partial_versions
    ADD CONSTRAINT partial_versions_partial_id_fkey FOREIGN KEY (partial_id) REFERENCES public.partials(id) ON DELETE CASCADE;

--
-- Name: partials partials_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.partials
    ADD CONSTRAINT partials_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_attachments policy_attachments_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_attachments
    ADD CONSTRAINT policy_attachments_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_attachments policy_attachments_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_attachments
    ADD CONSTRAINT policy_attachments_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.policy_pipelines(id) ON DELETE CASCADE;

--
-- Name: policy_decisions policy_decisions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_decisions
    ADD CONSTRAINT policy_decisions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_packs policy_packs_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_packs
    ADD CONSTRAINT policy_packs_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_pipelines policy_pipelines_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_pipelines
    ADD CONSTRAINT policy_pipelines_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_prompt_pins policy_prompt_pins_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_prompt_pins
    ADD CONSTRAINT policy_prompt_pins_org_id_fkey FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE;

--
-- Name: policy_prompt_pins policy_prompt_pins_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_prompt_pins
    ADD CONSTRAINT policy_prompt_pins_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES policy_pipelines(id) ON DELETE CASCADE;

--
-- Name: policy_versions policy_versions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_versions
    ADD CONSTRAINT policy_versions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: policy_versions policy_versions_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.policy_versions
    ADD CONSTRAINT policy_versions_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.policy_pipelines(id) ON DELETE CASCADE;

--
-- Name: principal_delegations principal_delegations_grantor_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.principal_delegations
    ADD CONSTRAINT principal_delegations_grantor_id_fkey FOREIGN KEY (grantor_id) REFERENCES public.admin_users(id);

--
-- Name: principal_delegations principal_delegations_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.principal_delegations
    ADD CONSTRAINT principal_delegations_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: principal_delegations principal_delegations_subject_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.principal_delegations
    ADD CONSTRAINT principal_delegations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES public.agent_keys(id);

--
-- Name: prompt_labels prompt_labels_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_labels
    ADD CONSTRAINT prompt_labels_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: prompt_labels prompt_labels_prompt_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_labels
    ADD CONSTRAINT prompt_labels_prompt_id_fkey FOREIGN KEY (prompt_id) REFERENCES public.prompts(id) ON DELETE CASCADE;

--
-- Name: prompt_labels prompt_labels_prompt_version_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_labels
    ADD CONSTRAINT prompt_labels_prompt_version_fkey FOREIGN KEY (prompt_id, version) REFERENCES public.prompt_versions(prompt_id, version) ON DELETE CASCADE;

--
-- Name: prompt_versions prompt_versions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_versions
    ADD CONSTRAINT prompt_versions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: prompt_versions prompt_versions_prompt_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompt_versions
    ADD CONSTRAINT prompt_versions_prompt_id_fkey FOREIGN KEY (prompt_id) REFERENCES public.prompts(id) ON DELETE CASCADE;

--
-- Name: prompts prompts_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.prompts
    ADD CONSTRAINT prompts_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: request_attempt_sets request_attempt_sets_invocation_id_admission_org_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_attempt_sets
    ADD CONSTRAINT request_attempt_sets_invocation_id_admission_org_fkey FOREIGN KEY (invocation_id, admission_org) REFERENCES public.request_admissions(invocation_id, org_id);

--
-- Name: request_attempt_sets request_attempt_sets_row_key_org_id_invocation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_attempt_sets
    ADD CONSTRAINT request_attempt_sets_row_key_org_id_invocation_id_fkey FOREIGN KEY (row_key, org_id, invocation_id) REFERENCES public.request_logs(id, org_id, invocation_id) ON DELETE CASCADE;

--
-- Name: request_attempts request_attempts_org_id_invocation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_attempts
    ADD CONSTRAINT request_attempts_org_id_invocation_id_fkey FOREIGN KEY (org_id, invocation_id) REFERENCES public.request_attempt_sets(org_id, invocation_id) ON DELETE CASCADE;

--
-- Name: request_logs request_logs_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_logs
    ADD CONSTRAINT request_logs_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: request_logs request_logs_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_logs
    ADD CONSTRAINT request_logs_session_id_fkey FOREIGN KEY (session_id) REFERENCES public.sessions(id);

--
-- Name: request_payload_grants request_payload_grants_grantee_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_payload_grants
    ADD CONSTRAINT request_payload_grants_grantee_fkey FOREIGN KEY (grantee) REFERENCES public.admin_users(id);

--
-- Name: request_payload_grants request_payload_grants_grantor_root_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_payload_grants
    ADD CONSTRAINT request_payload_grants_grantor_root_fkey FOREIGN KEY (grantor_root) REFERENCES public.admin_users(id);

--
-- Name: request_payload_grants request_payload_grants_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_payload_grants
    ADD CONSTRAINT request_payload_grants_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: request_terminal_facts request_terminal_facts_invocation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.request_terminal_facts
    ADD CONSTRAINT request_terminal_facts_invocation_fkey FOREIGN KEY (invocation_id, org_id) REFERENCES public.request_admissions(invocation_id, org_id);

--
-- Name: routing_rules routing_rules_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.routing_rules
    ADD CONSTRAINT routing_rules_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: scim_identities scim_identities_admin_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_identities
    ADD CONSTRAINT scim_identities_admin_user_id_fkey FOREIGN KEY (admin_user_id) REFERENCES public.admin_users(id) ON DELETE CASCADE;

--
-- Name: scim_identities scim_identities_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_identities
    ADD CONSTRAINT scim_identities_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: scim_tokens scim_tokens_created_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_tokens
    ADD CONSTRAINT scim_tokens_created_by_fkey FOREIGN KEY (created_by) REFERENCES public.admin_users(id) ON DELETE CASCADE;

--
-- Name: scim_tokens scim_tokens_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scim_tokens
    ADD CONSTRAINT scim_tokens_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: security_inbox security_inbox_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.security_inbox
    ADD CONSTRAINT security_inbox_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: session_keys session_keys_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.session_keys
    ADD CONSTRAINT session_keys_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: session_keys session_keys_parent_api_key_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.session_keys
    ADD CONSTRAINT session_keys_parent_api_key_id_fkey FOREIGN KEY (parent_api_key_id) REFERENCES public.api_keys(id) ON DELETE CASCADE;

--
-- Name: sessions sessions_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id);

--
-- Name: sso_group_role_rules sso_group_role_rules_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sso_group_role_rules
    ADD CONSTRAINT sso_group_role_rules_org_id_fkey FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE;

--
-- Name: sso_role_grants sso_role_grants_org_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sso_role_grants
    ADD CONSTRAINT sso_role_grants_org_id_fkey FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE;

--
-- Name: sso_role_grants sso_role_grants_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sso_role_grants
    ADD CONSTRAINT sso_role_grants_user_id_fkey FOREIGN KEY (user_id) REFERENCES admin_users(id) ON DELETE CASCADE;

--
-- Name: team_budgets team_budgets_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_budgets
    ADD CONSTRAINT team_budgets_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id) ON DELETE CASCADE;

--
-- Name: team_model_whitelist team_model_whitelist_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_model_whitelist
    ADD CONSTRAINT team_model_whitelist_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id) ON DELETE CASCADE;

--
-- Name: team_retention_policies team_retention_policies_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_retention_policies
    ADD CONSTRAINT team_retention_policies_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id) ON DELETE CASCADE;

--
-- Name: team_spend_monthly team_spend_monthly_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_spend_monthly
    ADD CONSTRAINT team_spend_monthly_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.organizations_teams(id) ON DELETE CASCADE;

--
-- Name: tool_policies tool_policies_org_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_policies
    ADD CONSTRAINT tool_policies_org_fkey FOREIGN KEY (org_id) REFERENCES public.organizations(id) ON DELETE CASCADE;

--
-- Name: webhook_deliveries webhook_deliveries_subscription_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.webhook_subscriptions(id) ON DELETE CASCADE;

--
-- Name: analytics_rollup_hourly; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.analytics_rollup_hourly ENABLE ROW LEVEL SECURITY;

--
-- Name: label_rollup_hourly; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.label_rollup_hourly ENABLE ROW LEVEL SECURITY;

--
-- Name: mcp_server_credentials; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.mcp_server_credentials ENABLE ROW LEVEL SECURITY;

--
-- Name: mcp_user_credentials; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.mcp_user_credentials ENABLE ROW LEVEL SECURITY;

--
-- Name: member_invites; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.member_invites ENABLE ROW LEVEL SECURITY;

--
-- Name: messages; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.messages ENABLE ROW LEVEL SECURITY;

--
-- Name: org_custom_models; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.org_custom_models ENABLE ROW LEVEL SECURITY;

--
-- Name: mcp_server_credentials org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.mcp_server_credentials USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: mcp_user_credentials org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.mcp_user_credentials USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: member_invites org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.member_invites USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: org_custom_models org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.org_custom_models USING (((org_id)::text = current_setting('app.current_org'::text, true))) WITH CHECK (((org_id)::text = current_setting('app.current_org'::text, true)));


--
-- Name: org_onboarding org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.org_onboarding USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: org_provider_credentials org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.org_provider_credentials USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: partials org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.partials USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: policy_attachments org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.policy_attachments USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: policy_decisions org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.policy_decisions USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: policy_pipelines org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.policy_pipelines USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: policy_versions org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.policy_versions USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: prompt_labels org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.prompt_labels USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: prompt_versions org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.prompt_versions USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: prompts org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.prompts USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));


--
-- Name: org_onboarding; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.org_onboarding ENABLE ROW LEVEL SECURITY;

--
-- Name: org_provider_credentials; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.org_provider_credentials ENABLE ROW LEVEL SECURITY;

--
-- Name: partials; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.partials ENABLE ROW LEVEL SECURITY;

--
-- Name: policy_attachments; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_attachments ENABLE ROW LEVEL SECURITY;

--
-- Name: policy_decisions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_decisions ENABLE ROW LEVEL SECURITY;

--
-- Name: policy_pipelines; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_pipelines ENABLE ROW LEVEL SECURITY;

--
-- Name: policy_versions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_versions ENABLE ROW LEVEL SECURITY;

--
-- Name: prompt_labels; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.prompt_labels ENABLE ROW LEVEL SECURITY;

--
-- Name: prompt_versions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.prompt_versions ENABLE ROW LEVEL SECURITY;

--
-- Name: prompts; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.prompts ENABLE ROW LEVEL SECURITY;

--
-- Name: analytics_rollup_hourly region_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY region_isolation ON public.analytics_rollup_hourly USING ((home_region = current_setting('app.region'::text, true))) WITH CHECK ((home_region = current_setting('app.region'::text, true)));


--
-- Name: label_rollup_hourly region_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY region_isolation ON public.label_rollup_hourly USING ((home_region = current_setting('app.region'::text, true))) WITH CHECK ((home_region = current_setting('app.region'::text, true)));


--
-- Name: messages region_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY region_isolation ON public.messages USING ((home_region = current_setting('app.region'::text, true))) WITH CHECK ((home_region = current_setting('app.region'::text, true)));


--
-- Name: request_logs region_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY region_isolation ON public.request_logs USING ((home_region = current_setting('app.region'::text, true))) WITH CHECK ((home_region = current_setting('app.region'::text, true)));


--
-- Name: sessions region_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY region_isolation ON public.sessions USING ((home_region = current_setting('app.region'::text, true))) WITH CHECK ((home_region = current_setting('app.region'::text, true)));


--
-- Name: request_logs; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.request_logs ENABLE ROW LEVEL SECURITY;

--
-- Name: sessions; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.sessions ENABLE ROW LEVEL SECURITY;

--
-- PostgreSQL database dump complete
--


-- Row-level security and isolation policies added by the squashed chain,
-- carried over verbatim (0025 enables dataclass_taxonomies without FORCE
-- by design; every other added table is ENABLE + FORCE).

--
-- Name: tool_policies enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.tool_policies ENABLE ROW LEVEL SECURITY;

--
-- Name: tool_policies force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.tool_policies FORCE ROW LEVEL SECURITY;

--
-- Name: canary_rollouts enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.canary_rollouts ENABLE ROW LEVEL SECURITY;

--
-- Name: canary_rollouts force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.canary_rollouts FORCE ROW LEVEL SECURITY;

--
-- Name: canary_rollout_versions enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.canary_rollout_versions ENABLE ROW LEVEL SECURITY;

--
-- Name: canary_rollout_versions force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.canary_rollout_versions FORCE ROW LEVEL SECURITY;

--
-- Name: org_credential_pool_state enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.org_credential_pool_state ENABLE ROW LEVEL SECURITY;

--
-- Name: org_credential_pool_state force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.org_credential_pool_state FORCE ROW LEVEL SECURITY;

--
-- Name: partial_versions enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.partial_versions ENABLE ROW LEVEL SECURITY;

--
-- Name: partial_versions force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.partial_versions FORCE ROW LEVEL SECURITY;

--
-- Name: policy_prompt_pins enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_prompt_pins ENABLE ROW LEVEL SECURITY;

--
-- Name: policy_prompt_pins force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.policy_prompt_pins FORCE ROW LEVEL SECURITY;

--
-- Name: fleet_installations enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.fleet_installations ENABLE ROW LEVEL SECURITY;

--
-- Name: fleet_installations force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.fleet_installations FORCE ROW LEVEL SECURITY;

--
-- Name: dataclass_taxonomies enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dataclass_taxonomies ENABLE ROW LEVEL SECURITY;

--
-- Name: secevents_documents enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.secevents_documents ENABLE ROW LEVEL SECURITY;

--
-- Name: secevents_documents force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.secevents_documents FORCE ROW LEVEL SECURITY;

--
-- Name: security_inbox enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.security_inbox ENABLE ROW LEVEL SECURITY;

--
-- Name: security_inbox force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.security_inbox FORCE ROW LEVEL SECURITY;

--
-- Name: dimensional_components enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_components ENABLE ROW LEVEL SECURITY;

--
-- Name: dimensional_components force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_components FORCE ROW LEVEL SECURITY;

--
-- Name: dimensional_meters enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_meters ENABLE ROW LEVEL SECURITY;

--
-- Name: dimensional_meters force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_meters FORCE ROW LEVEL SECURITY;

--
-- Name: request_attempt_sets enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.request_attempt_sets ENABLE ROW LEVEL SECURITY;

--
-- Name: request_attempt_sets force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.request_attempt_sets FORCE ROW LEVEL SECURITY;

--
-- Name: request_attempts enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.request_attempts ENABLE ROW LEVEL SECURITY;

--
-- Name: request_attempts force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.request_attempts FORCE ROW LEVEL SECURITY;

--
-- Name: dimensional_methods enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_methods ENABLE ROW LEVEL SECURITY;

--
-- Name: dimensional_methods force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_methods FORCE ROW LEVEL SECURITY;

--
-- Name: eco_units enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.eco_units ENABLE ROW LEVEL SECURITY;

--
-- Name: eco_units force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.eco_units FORCE ROW LEVEL SECURITY;

--
-- Name: carbon_credit_certificates enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.carbon_credit_certificates ENABLE ROW LEVEL SECURITY;

--
-- Name: carbon_credit_certificates force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.carbon_credit_certificates FORCE ROW LEVEL SECURITY;

--
-- Name: dimensional_reports enable; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_reports ENABLE ROW LEVEL SECURITY;

--
-- Name: dimensional_reports force; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.dimensional_reports FORCE ROW LEVEL SECURITY;

--
-- Name: tool_policies org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.tool_policies USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: canary_rollouts org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.canary_rollouts USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: canary_rollout_versions org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.canary_rollout_versions USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: org_credential_pool_state org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.org_credential_pool_state USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: partial_versions org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.partial_versions
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

--
-- Name: policy_prompt_pins org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON policy_prompt_pins
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

--
-- Name: fleet_installations org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON fleet_installations
  USING (org_id = NULLIF(current_setting('app.current_org', true), ''))
  WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), ''));

--
-- Name: dataclass_taxonomies org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.dataclass_taxonomies USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid)) WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: secevents_documents org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.secevents_documents
  USING (org_id = NULLIF(current_setting('app.current_org', true), ''))
  WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), ''));

--
-- Name: security_inbox org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.security_inbox
  USING (org_id = (NULLIF(current_setting('app.current_org', true), ''))::uuid)
  WITH CHECK (org_id = (NULLIF(current_setting('app.current_org', true), ''))::uuid);

--
-- Name: dimensional_components org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.dimensional_components
    USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))
    WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: dimensional_meters org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.dimensional_meters
    USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))
    WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));

--
-- Name: request_attempt_sets org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.request_attempt_sets USING (org_id = nullif(current_setting('app.current_org', true), '')::uuid);

--
-- Name: request_attempts org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.request_attempts USING (org_id = nullif(current_setting('app.current_org', true), '')::uuid);

--
-- Name: dimensional_methods org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.dimensional_methods
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

--
-- Name: eco_units org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.eco_units
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

--
-- Name: carbon_credit_certificates org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.carbon_credit_certificates
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

--
-- Name: dimensional_reports org_isolation; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY org_isolation ON public.dimensional_reports
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

