-- Structural reverse: drops both ledgers with their rows. Unit definitions
-- and certificate records, lifecycle included, are lost; recorded emission
-- results in dimensional_components are untouched. Retire every reader and
-- writer of both ledgers and back them up before rollback.
DROP TABLE public.carbon_credit_certificates;
DROP TABLE public.eco_units;
DROP FUNCTION public.protect_carbon_credit_certificate();
DROP FUNCTION public.protect_eco_unit();
