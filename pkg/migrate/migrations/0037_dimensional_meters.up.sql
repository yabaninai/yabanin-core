-- expand-contract: expand — additive dimensional meter/source registry.
--
-- One org-scoped row per (meter, version) of a registered definition: the
-- unit, declared source and measurement boundary its observations carry
-- verbatim. Append-only: a changed definition lands as version N+1 and
-- never rewrites an earlier row, so a stored observation keeps the meaning
-- its unit had at admission. Units are never converted.
--
-- Scope mirrors dimensional_components (0035): FORCE row-level security on
-- the org GUC, plus the store's explicit org predicate on every statement.
-- Pure additive: one new table and no change to any existing shape.
-- Rollback is the paired down migration, which drops only this registry.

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
    CONSTRAINT dimensional_meters_org_id_fkey FOREIGN KEY (org_id)
        REFERENCES public.organizations (id) ON DELETE CASCADE,
    CONSTRAINT dimensional_meters_boundary_check
        CHECK (boundary = ANY (ARRAY['measurement'::text, 'allocation'::text])),
    CONSTRAINT dimensional_meters_version_check
        CHECK (version > 0)
);

ALTER TABLE public.dimensional_meters ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.dimensional_meters FORCE ROW LEVEL SECURITY;

CREATE POLICY org_isolation ON public.dimensional_meters
    USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))
    WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid));
