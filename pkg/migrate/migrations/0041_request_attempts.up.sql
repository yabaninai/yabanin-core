-- expand-contract: expand — retain sealed attempt metadata with its physical log row.
CREATE UNIQUE INDEX request_logs_attempt_parent ON public.request_logs (id, org_id, invocation_id);

CREATE TABLE public.request_attempt_sets (
    row_key bigint PRIMARY KEY,
    org_id uuid NOT NULL,
    invocation_id uuid NOT NULL,
    admission_org text GENERATED ALWAYS AS (org_id::text) STORED,
    schema_version integer NOT NULL CHECK (schema_version > 0),
    coverage text NOT NULL CHECK (coverage IN ('complete','partial')),
    sealed_at timestamptz NOT NULL DEFAULT now(),
    seal_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    UNIQUE (org_id, invocation_id),
    FOREIGN KEY (row_key, org_id, invocation_id) REFERENCES public.request_logs (id, org_id, invocation_id) ON DELETE CASCADE,
    FOREIGN KEY (invocation_id, admission_org) REFERENCES public.request_admissions (invocation_id, org_id)
);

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
    UNIQUE (org_id, invocation_id, continuation),
    FOREIGN KEY (org_id, invocation_id) REFERENCES public.request_attempt_sets (org_id, invocation_id)
        ON DELETE CASCADE
);

ALTER TABLE public.request_attempt_sets ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.request_attempt_sets FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.request_attempt_sets USING (org_id = nullif(current_setting('app.current_org', true), '')::uuid);
ALTER TABLE public.request_attempts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.request_attempts FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.request_attempts USING (org_id = nullif(current_setting('app.current_org', true), '')::uuid);

-- Only the sealing transaction can add children. Parent retention removes them by cascade.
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
CREATE TRIGGER request_attempt_immutable BEFORE INSERT OR UPDATE OR DELETE ON public.request_attempts
    FOR EACH ROW EXECUTE FUNCTION public.request_attempt_immutable();
CREATE TRIGGER request_attempt_set_immutable BEFORE UPDATE OR DELETE ON public.request_attempt_sets
    FOR EACH ROW EXECUTE FUNCTION public.request_attempt_immutable();
