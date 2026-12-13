-- Refuse rollback while any observation depends on CSV identity. Dropping the
-- column would erase durable collision-arbitration evidence. The lock keeps
-- concurrent writes from crossing the check/drop boundary; row_security=off
-- makes incomplete FORCE-RLS visibility an error instead of a false empty set.
LOCK TABLE public.dimensional_components IN ACCESS EXCLUSIVE MODE;

SET LOCAL row_security = off;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.dimensional_components
        WHERE csv_external_id IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot roll back dimensional CSV identity while CSV observations exist';
    END IF;
END
$$;

DROP INDEX public.ux_dimensional_components_csv_identity;

ALTER TABLE public.dimensional_components
    DROP CONSTRAINT dimensional_components_csv_external_id_check,
    DROP COLUMN csv_external_id;
