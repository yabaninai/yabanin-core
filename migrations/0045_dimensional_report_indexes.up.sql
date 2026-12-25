-- expand-contract: expand — index the scoped report window and reverse lineage.
--
-- The window key is the raw (event_time_unix, event_time_nanos) row pair, and
-- a btree can seek a row comparison on plain columns: each member is matched
-- against its own key column's operator class with the same strategy number,
-- so the numeric seconds carrier and the integer nanoseconds carrier never
-- need one shared operator family. (unix, nanos) keeps the instant order
-- exactly for every stored instant: the writer (dimensionalInstantArgs) stores
-- a floored whole second (int64-wrap corrected, so the numeric second is the
-- true mathematical second) with a normalized fraction in [0, 999999999], so
-- lexicographic pair order equals numeric instant order and ORDER BY
-- (event_time_unix, event_time_nanos) is index-ordered.
CREATE INDEX idx_dimensional_report_window ON public.dimensional_components
    (org_id, tenant_id, meter, event_time_unix, event_time_nanos);

CREATE INDEX idx_dimensional_report_successor ON public.dimensional_components
    (org_id, tenant_id, corrects_event_id, corrects_component_id)
    WHERE corrects_event_id IS NOT NULL;

CREATE INDEX idx_dimensional_report_request ON public.request_logs (org_id, request_id, home_region)
    WHERE request_id IS NOT NULL AND COALESCE(ab_group, '') <> 'shadow';
