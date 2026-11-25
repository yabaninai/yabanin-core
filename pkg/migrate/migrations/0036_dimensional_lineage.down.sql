-- Contract for 0036_dimensional_lineage: drops the lineage lookup index and
-- the resolved-binding column. Stored rows are otherwise untouched —
-- dimensional_components and its data survive; only the lineage probe loses
-- its dedicated index path and the recorded predecessor bindings are
-- forgotten (the pre-0036 storage shape). Run this only together with
-- retired 0036 writers and readers.

DROP INDEX IF EXISTS public.idx_dimensional_components_lineage;

ALTER TABLE public.dimensional_components
    DROP COLUMN IF EXISTS corrects_event_id;
