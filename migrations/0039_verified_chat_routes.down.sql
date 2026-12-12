-- expand-contract: contract. Disable verified routes before reverting the reader.
LOCK TABLE public.org_custom_models IN ACCESS EXCLUSIVE MODE;
SET LOCAL row_security = off;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.org_custom_models WHERE chat_verified_at IS NOT NULL) THEN
        RAISE EXCEPTION 'disable verified chat routes before reverting migration 0039';
    END IF;
END;
$$;
DROP TRIGGER org_chat_verification_guard ON public.org_custom_models;
DROP FUNCTION public.invalidate_chat_verification();
ALTER TABLE public.org_custom_models DROP COLUMN chat_verified_at;
