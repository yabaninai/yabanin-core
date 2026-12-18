-- expand-contract: expand. Existing activations keep their original labels.
-- An existing label alone cannot prove which bytes an operator selected.
ALTER TABLE guard_pack_state
    ADD COLUMN revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    ADD COLUMN active_manifest_sha256 text NOT NULL DEFAULT '',
    ADD COLUMN previous_manifest_sha256 text NOT NULL DEFAULT '',
    ADD CONSTRAINT guard_pack_active_pin CHECK (
        (active_manifest_sha256 = '' AND (revision = 0 OR active_version = 'core')) OR
        (active_manifest_sha256 ~ '^[0-9a-f]{64}$' AND active_version <> 'core' AND revision > 0)
    ),
    ADD CONSTRAINT guard_pack_previous_pin CHECK (
        previous_manifest_sha256 = '' OR
        (previous_manifest_sha256 ~ '^[0-9a-f]{64}$' AND previous_version NOT IN ('', 'core'))
    );

-- Older writers can otherwise move a pinned label without moving its proof.
CREATE FUNCTION guard_pack_check_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.revision > 0 AND NEW.revision <> OLD.revision + 1 THEN
        RAISE EXCEPTION 'stale guard pack revision';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_pack_revision_change BEFORE UPDATE ON guard_pack_state
    FOR EACH ROW EXECUTE FUNCTION guard_pack_check_revision();
