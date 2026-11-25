-- Contract for 0036_dimensional_lineage_index: drops the additive lineage
-- lookup index. No stored row is affected — dimensional_components and its
-- data survive untouched; only the lineage-resolution probe loses its
-- dedicated index path. Run this only together with retired 0036 writers
-- and readers.

DROP INDEX IF EXISTS public.idx_dimensional_components_lineage;
