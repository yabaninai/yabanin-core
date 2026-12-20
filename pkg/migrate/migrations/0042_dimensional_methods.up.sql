-- expand-contract: expand — pinned calculation documents and derived component input identities.
--
-- One org-scoped row per (method_id, version) of an admitted calculation
-- method. The document is stored as the exact bytes that were admitted and
-- digest is derived from them, so a result that carries a version's digest
-- can always be recomputed from that version. Append-only: a changed method
-- lands as version N+1. The trigger refuses UPDATE and DELETE, except the
-- delete cascade that removes an organization together with its records.
--
-- dimensional_components.method_inputs is the observation set a method
-- result was computed from, NULL on every other row; nothing is backfilled.
--
-- Scope mirrors dimensional_components (0035): FORCE row-level security on
-- the org GUC, plus the store's explicit org predicate on every statement.
-- Pure additive. Rollback is the paired down migration, which drops the
-- methods and the input bindings and keeps every component quantity.

CREATE TABLE public.dimensional_methods (
    org_id uuid NOT NULL,
    method_id text NOT NULL,
    version integer NOT NULL CHECK (version > 0),
    document bytea NOT NULL CHECK (octet_length(document) BETWEEN 1 AND 8192),
    digest text GENERATED ALWAYS AS (encode(sha256(document), 'hex')) STORED,
    PRIMARY KEY (org_id, method_id, version),
    CONSTRAINT dimensional_methods_org_id_fkey FOREIGN KEY (org_id)
        REFERENCES public.organizations (id) ON DELETE CASCADE
);
ALTER TABLE public.dimensional_methods ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.dimensional_methods FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.dimensional_methods
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);

CREATE FUNCTION public.protect_dimensional_method() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Removing the owning organization also retires all its accounting records.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.organizations WHERE id = OLD.org_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'dimensional method versions are immutable';
END;
$$;
CREATE TRIGGER dimensional_method_immutable BEFORE UPDATE OR DELETE ON public.dimensional_methods
    FOR EACH ROW EXECUTE FUNCTION public.protect_dimensional_method();

ALTER TABLE public.dimensional_components ADD COLUMN method_inputs jsonb;
