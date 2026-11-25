-- expand-contract: expand — additive lineage storage + lookup index for the
-- dimensional cost-component store (CM-00-03).
--
-- 1. The resolved binding. Every accepted correction stores the RESOLVED
--    predecessor's event_id (corrects_event_id): lineage is decided once,
--    at admission, and from then on is what the stored binding says. A
--    later predecessor carrying the same component_id under a new event id
--    cannot orphan or re-point an existing correction; a replay's dedup
--    verdict rides the stored binding instead of a live re-resolution; and
--    a row whose reference predates this column (legacy data) stays NULL.
--
-- 2. The single-candidate backfill. Existing CM-00-02 rows that carry a
--    correction reference but no recorded resolution get that resolution
--    ONLY where the referenced id has exactly one same-tenant candidate
--    row (org-scoped) AND that candidate passes the same value-binding
--    pair contract the admission gate enforces (the correction's event_id
--    differs; meter and unit match). Ambiguous or pair-incompatible
--    references stay NULL on purpose: guessing would fabricate lineage,
--    and the store refuses such replays fail-closed instead.
--
-- 3. The lineage lookup index. The gate's candidate probes (same-tenant
--    count, cross-tenant EXISTS, single-candidate resolution) filter on
--    (org_id, tenant_id, component_id): the delivery-identity primary
--    key's leading prefix does not serve that probe, so every lineage
--    resolution would otherwise scan the table. The index is deliberately
--    NON-unique — multiple events may legitimately carry the same
--    component_id, and that multi-row case is exactly the ambiguity the
--    gate must detect; a unique index would turn lineage ambiguity into an
--    admission failure.
--
-- Pure additive: one nullable column, one backfill touching only rows the
-- column itself covers, one new index. No existing column, constraint or
-- policy of dimensional_components changes; reads, writes and the replay
-- arbiter (ON CONFLICT ON CONSTRAINT dimensional_components_pkey) are
-- unaffected; request_logs and every monetary read stay untouched.

ALTER TABLE public.dimensional_components
    ADD COLUMN corrects_event_id text;

UPDATE public.dimensional_components AS c
SET corrects_event_id = p.event_id
FROM public.dimensional_components AS p
WHERE c.corrects_component_id <> ''
  AND c.corrects_event_id IS NULL
  AND p.org_id = c.org_id
  AND p.tenant_id = c.tenant_id
  AND p.component_id = c.corrects_component_id
  AND p.event_id <> c.event_id
  AND p.meter = c.meter
  AND p.unit = c.unit
  AND (SELECT count(*) FROM public.dimensional_components AS q
       WHERE q.org_id = c.org_id
         AND q.tenant_id = c.tenant_id
         AND q.component_id = c.corrects_component_id) = 1;

CREATE INDEX idx_dimensional_components_lineage
    ON public.dimensional_components USING btree (org_id, tenant_id, component_id);
