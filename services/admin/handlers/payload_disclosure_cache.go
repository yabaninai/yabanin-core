package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// Export streams and request-detail responses can contain protected payloads;
// grant issuance returns a bearer token. Their handler headers run too late to
// cover middleware refusals, so mark these matched routes before any response.
// The export pattern is static and distinct from the {request_id} detail route.
const (
	payloadGrantRoute  = "/api/root/payload-grants"
	requestExportRoute = "/api/organizations/{id}/requests/export"
	requestDetailRoute = "/api/organizations/{id}/requests/{request_id}"
)

// payloadDisclosureNoStore marks every request the router addresses to a
// payload-disclosure route, before anything can answer. The router's own
// matcher decides (Find), so the marking follows the production routing
// exactly and a sibling such as .../requests/stats, which the tree prefers
// over the detail route, is left alone.
func payloadDisclosureNoStore(router *chi.Mux) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch router.Find(chi.NewRouteContext(), r.Method, requestRoutePath(r)) {
			case payloadGrantRoute, requestExportRoute, requestDetailRoute, requestDetailRoute + "/attempts", guardCompareSampleRoute:
				w.Header().Set("Cache-Control", "no-store")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requestRoutePath is the path chi routes a request on: the encoded form
// when the URL carries one, the decoded path otherwise.
func requestRoutePath(r *http.Request) string {
	if r.URL.RawPath != "" {
		return r.URL.RawPath
	}
	if r.URL.Path == "" {
		return "/"
	}
	return r.URL.Path
}
