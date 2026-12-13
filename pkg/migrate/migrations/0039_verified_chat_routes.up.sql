-- expand-contract: expand. Existing organization routes carry no verification.
ALTER TABLE public.org_custom_models ADD COLUMN chat_verified_at timestamptz;

-- A legacy writer can update a credential or endpoint without knowing about
-- verification. Never let the old verification travel with that change.
CREATE FUNCTION public.invalidate_chat_verification() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT NEW.enabled OR
       (NEW.org_id, NEW.model_name, NEW.provider, NEW.upstream_url,
        NEW.upstream_api_key, NEW.key_version, NEW.region)
       IS DISTINCT FROM
       (OLD.org_id, OLD.model_name, OLD.provider, OLD.upstream_url,
        OLD.upstream_api_key, OLD.key_version, OLD.region) THEN
        NEW.chat_verified_at := NULL;
        IF OLD.chat_verified_at IS NOT NULL AND NEW.key_version = OLD.key_version THEN
            NEW.key_version := OLD.key_version + 1;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER org_chat_verification_guard BEFORE UPDATE ON public.org_custom_models
    FOR EACH ROW EXECUTE FUNCTION public.invalidate_chat_verification();
