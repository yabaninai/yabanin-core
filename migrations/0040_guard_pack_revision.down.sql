-- expand-contract: contract. Do not downgrade a pinned active pack.
LOCK TABLE guard_pack_state IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM guard_pack_state WHERE revision > 0 AND active_version <> 'core') THEN
        RAISE EXCEPTION 'restore built-in guard hooks before removing guard pack revision checks';
    END IF;
END;
$$;

DROP TRIGGER guard_pack_revision_change ON guard_pack_state;
DROP FUNCTION guard_pack_check_revision();
ALTER TABLE guard_pack_state
    DROP COLUMN previous_manifest_sha256,
    DROP COLUMN active_manifest_sha256,
    DROP COLUMN revision;
