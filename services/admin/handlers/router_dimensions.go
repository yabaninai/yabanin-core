package handlers

import "github.com/go-chi/chi/v5"

// mountDimensions registers dimensional routes on the protected session/CSRF group; handlers enforce org grants.
func (h *AdminHandlers) mountDimensions(protected chi.Router) {
	protected.Get("/api/admin/meters", h.DimensionalMetersList())
	protected.Post("/api/admin/meters", h.DimensionalMetersRegister())
	protected.Post("/api/admin/dimensions/observations", h.DimensionalObservationsIngest())
	protected.Post("/api/admin/dimensions/import/csv", h.DimensionalCSVImport())
	protected.Get("/api/admin/dimensions/components", h.DimensionalComponentsQuery())
	protected.Get("/api/admin/dimensions/report", h.dimensionalReport)
	protected.Get("/api/admin/dimensions/report-presets", h.dimensionalReportPreset)
	protected.Put("/api/admin/dimensions/report-presets", h.dimensionalReportPreset)
}
