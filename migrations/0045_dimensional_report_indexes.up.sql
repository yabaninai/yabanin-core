-- expand-contract: expand — index the scoped report window and reverse lineage.
CREATE INDEX idx_dimensional_report_window ON public.dimensional_components
    (org_id, tenant_id, meter, event_time_unix, event_time_nanos);

CREATE INDEX idx_dimensional_report_successor ON public.dimensional_components
    (org_id, tenant_id, corrects_event_id, corrects_component_id)
    WHERE corrects_event_id IS NOT NULL;

CREATE INDEX idx_dimensional_report_request ON public.request_logs (org_id, request_id, home_region)
    WHERE request_id IS NOT NULL AND COALESCE(ab_group, '') <> 'shadow';
