-- expand-contract: expand — additive lineage lookup index for the dimensional
-- cost-component store (CM-00-03). The correction-lineage gate counts the
-- stored candidates a corrected component's reference names: same-tenant
-- matches per (org_id, tenant_id, component_id), then org-wide matches under
-- other tenants. The delivery-identity primary key's leading org_id/tenant_id
-- prefix does not serve that probe, so every lineage resolution would
-- otherwise scan the table. The index is deliberately NON-unique: multiple
-- events may legitimately carry the same component_id, and that multi-row
-- case is exactly the ambiguity the gate must detect — a unique index would
-- turn lineage ambiguity into an admission failure.
--
-- Pure additive: a new index only. No row, column, constraint or policy of
-- dimensional_components changes; reads, writes and the replay arbiter
-- (ON CONFLICT ON CONSTRAINT dimensional_components_pkey) are unaffected;
-- request_logs and every monetary read stay untouched.

CREATE INDEX idx_dimensional_components_lineage
    ON public.dimensional_components USING btree (org_id, tenant_id, component_id);
