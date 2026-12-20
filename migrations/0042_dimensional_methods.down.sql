-- Structural reverse: component quantities stay; method documents and input bindings are lost.
ALTER TABLE public.dimensional_components DROP COLUMN method_inputs;
DROP TABLE public.dimensional_methods;
DROP FUNCTION public.protect_dimensional_method();
