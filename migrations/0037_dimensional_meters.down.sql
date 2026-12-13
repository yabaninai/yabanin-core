-- Contract for 0037_dimensional_meters: drops the dimensional meter/source
-- registry (its RLS policies drop with the table). Observations stored in
-- dimensional_components are untouched. Run this only together with retired
-- 0037 writers and readers.

DROP TABLE IF EXISTS public.dimensional_meters;
