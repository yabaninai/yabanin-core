-- expand-contract: expand — private dimensional report definitions, no backfill.
CREATE TABLE public.dimensional_reports (
    org_id uuid NOT NULL REFERENCES public.organizations (id) ON DELETE CASCADE,
    owner_id uuid NOT NULL REFERENCES public.admin_users (id) ON DELETE CASCADE,
    definition_version integer NOT NULL CHECK (definition_version = 1),
    request_id text NOT NULL CHECK (octet_length(request_id) BETWEEN 1 AND 128),
    -- Preserve nanoseconds as text; SQL bounds the carrier length, not the window semantics.
    window_from text NOT NULL CHECK (octet_length(window_from) BETWEEN 20 AND 30),
    window_to text NOT NULL CHECK (octet_length(window_to) BETWEEN 20 AND 30),
    PRIMARY KEY (org_id, owner_id)
);

ALTER TABLE public.dimensional_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.dimensional_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY org_isolation ON public.dimensional_reports
    USING (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid)
    WITH CHECK (org_id = NULLIF(current_setting('app.current_org', true), '')::uuid);
