DROP INDEX public.idx_dimensional_report_request;
DROP INDEX public.idx_dimensional_report_successor;
DROP INDEX public.idx_dimensional_report_window;
ALTER TABLE public.dimensional_components DROP COLUMN event_time_unix_i;
