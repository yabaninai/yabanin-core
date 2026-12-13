-- expand-contract: expand — add the optional CSV delivery identity to the observation
-- itself. Existing JSON and historical rows remain NULL and continue using
-- the dimensional_components primary key as their replay arbiter.
--
-- The dimensional contract bounds identifiers to 128 bytes. This single
-- conditional constraint bounds every text member of the CSV key only when
-- a CSV identity is present; legacy/JSON rows remain unaffected. The maximum
-- key is five 128-byte text values plus a 16-byte UUID and tuple overhead,
-- safely below PostgreSQL's per-entry btree limit.

ALTER TABLE public.dimensional_components
    ADD COLUMN csv_external_id text,
    ADD CONSTRAINT dimensional_components_csv_external_id_check
        CHECK (csv_external_id IS NULL OR
               (octet_length(tenant_id) BETWEEN 1 AND 128 AND
                octet_length(meter) BETWEEN 1 AND 128 AND
                octet_length(source_kind) BETWEEN 1 AND 128 AND
                octet_length(source_ref) BETWEEN 1 AND 128 AND
                octet_length(csv_external_id) BETWEEN 1 AND 128));

CREATE UNIQUE INDEX ux_dimensional_components_csv_identity
    ON public.dimensional_components
       (org_id, tenant_id, meter, source_kind, source_ref, csv_external_id)
    WHERE csv_external_id IS NOT NULL;
