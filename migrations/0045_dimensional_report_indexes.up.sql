-- expand-contract: expand — store the int64 window carrier and index the scoped report window and reverse lineage.
--
-- The window bounds compare integers. Under row-level security the planner
-- only promotes leakproof operators into index quals
-- (restriction_is_securely_promotable), and the numeric comparison operators
-- are not leakproof while the int8/int4 operators are, so a numeric window
-- column would demote every bounded read into a whole-prefix scan with the
-- bounds re-checked as filters. event_time_unix_i is the whole-second int64
-- image of the stored numeric second: the writer (dimensionalInstantArgs)
-- stores a floored whole second with a normalized fraction in [0, 999999999],
-- so floor() is exact and the (int64 seconds, int4 nanos) pair keeps the
-- instant order exactly. Seconds outside int64 stay insertable with a NULL
-- carrier — time.Time reaches below the int64 second floor and time.Time.Unix
-- wraps there — and no int64-bounded window can address them. Each member of
-- a row comparison matches its own key column's operator class with the same
-- strategy number, so the int8 and int4 carriers never need one shared
-- operator family, and ORDER BY (event_time_unix_i, event_time_nanos) is
-- index-ordered.
ALTER TABLE public.dimensional_components
    ADD COLUMN event_time_unix_i bigint GENERATED ALWAYS AS (
        CASE
            WHEN event_time_unix >= '-9223372036854775808'::numeric
             AND event_time_unix <= '9223372036854775807'::numeric
            THEN floor(event_time_unix)::bigint
        END
    ) STORED;

CREATE INDEX idx_dimensional_report_window ON public.dimensional_components
    (org_id, tenant_id, meter, event_time_unix_i, event_time_nanos);

CREATE INDEX idx_dimensional_report_successor ON public.dimensional_components
    (org_id, tenant_id, corrects_event_id, corrects_component_id)
    WHERE corrects_event_id IS NOT NULL;

CREATE INDEX idx_dimensional_report_request ON public.request_logs (org_id, request_id, home_region)
    WHERE request_id IS NOT NULL AND COALESCE(ab_group, '') <> 'shadow';
