-- expand-contract: expand — internal eco unit definitions and carbon-credit evidence certificates.
--
-- Two ledgers, kept apart on purpose. eco_units holds each organization's
-- versioned internal eco unit: the exact decimal ratio that converts a
-- declared CO2e quantity into the unit (co2e_quantity_text of co2e_unit
-- per per_text units) and the uncertainty class inherited from the
-- emission factor version it cites. A stored version is never updated; a
-- changed ratio lands as version N+1. Balances are not stored here or
-- anywhere: they are derived at read time from recorded emission results
-- (dimensional_components), so nothing but a recorded result can move one.
--
-- carbon_credit_certificates holds certificate evidence with its own
-- lifecycle: recorded, then retired, then expired or revoked. Recording a
-- certificate verifies nothing (no registry is consulted), and the table
-- has no foreign key into any accounting table, so no gross emission total
-- changes when a row lands. The quantity is canonical decimal text; the
-- instants reach the timestamptz carrier microsecond-aligned (the store
-- refuses a finer instant rather than let the carrier truncate it).
--
-- Scope mirrors dimensional_components (0035): FORCE row-level security on
-- the org GUC, plus the store's explicit org predicate on every statement.
-- Pure additive: two new tables and no change to any existing shape.
-- Rollback is the paired down migration, which drops both tables.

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
    CONSTRAINT eco_units_org_id_fkey FOREIGN KEY (org_id)
        REFERENCES public.organizations (id) ON DELETE CASCADE,
    CONSTRAINT eco_units_version_check CHECK (version > 0),
    CONSTRAINT eco_units_co2e_unit_check CHECK (co2e_unit = 'gCO2e'::text),
    CONSTRAINT eco_units_factor_version_check CHECK (factor_version > 0),
    CONSTRAINT eco_units_uncertainty_class_check
        CHECK (uncertainty_class = ANY (ARRAY['measured'::text, 'modeled'::text]))
);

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
    CONSTRAINT carbon_credit_certificates_org_id_fkey FOREIGN KEY (org_id)
        REFERENCES public.organizations (id) ON DELETE CASCADE,
    CONSTRAINT carbon_credit_certificates_vintage_check
        CHECK (vintage BETWEEN 1 AND 9999),
    CONSTRAINT carbon_credit_certificates_status_check
        CHECK (status = ANY (ARRAY['recorded'::text, 'retired'::text, 'expired'::text, 'revoked'::text])),
    CONSTRAINT carbon_credit_certificates_digest_check
        CHECK (retirement_evidence_digest IS NULL OR retirement_evidence_digest ~ '^[0-9a-f]{64}$'),
    -- The retirement facts arrive together with the step out of "recorded"
    -- and stay as recorded when a retired certificate expires or is revoked.
    CONSTRAINT carbon_credit_certificates_retirement_check
        CHECK ((status = 'recorded'::text) = (retired_at IS NULL)
            AND (status = 'recorded'::text) = (retirement_evidence_digest IS NULL)),
    CONSTRAINT carbon_credit_certificates_retired_at_check
        CHECK (retired_at IS NULL OR retired_at >= issued_at)
);

ALTER TABLE public.eco_units ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.eco_units FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.eco_units
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

ALTER TABLE public.carbon_credit_certificates ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.carbon_credit_certificates FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.carbon_credit_certificates
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

CREATE FUNCTION public.protect_eco_unit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires its units.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'eco unit versions are immutable';
END;
$$;
CREATE TRIGGER eco_unit_immutable BEFORE UPDATE OR DELETE ON public.eco_units
    FOR EACH ROW EXECUTE FUNCTION public.protect_eco_unit();

CREATE FUNCTION public.protect_carbon_credit_certificate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires its certificates.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'carbon-credit certificate records are never deleted';
END;
$$;
CREATE TRIGGER carbon_credit_certificate_kept BEFORE DELETE ON public.carbon_credit_certificates
    FOR EACH ROW EXECUTE FUNCTION public.protect_carbon_credit_certificate();
