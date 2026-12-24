package handlers

import "github.com/go-chi/chi/v5"

// mountDimensions registers the dimensional meter registry, the observation
// ingest and the scoped component read on the protected (session+CSRF)
// group. Gates live in the handlers, like the neighboring org-scoped mounts.
func (h *AdminHandlers) mountDimensions(protected chi.Router) {
	protected.Get("/api/admin/meters", h.DimensionalMetersList())
	protected.Post("/api/admin/meters", h.DimensionalMetersRegister())
	protected.Post("/api/admin/dimensions/observations", h.DimensionalObservationsIngest())
	protected.Post("/api/admin/dimensions/import/csv", h.DimensionalCSVImport())
	protected.Get("/api/admin/dimensions/components", h.DimensionalComponentsQuery())
	protected.Get("/api/admin/dimensions/report-presets", h.dimensionalReportPreset)
	protected.Put("/api/admin/dimensions/report-presets", h.dimensionalReportPreset)
}
