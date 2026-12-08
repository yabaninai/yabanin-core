package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// The payload-disclosure routes: the root grant issuance (the 201 body is a
// bearer token) and the request detail read (the answer depends on the
// caller's grant, role and visibility). Their handlers set no-store too, but
// run last: a middleware denial answered without it could be served from a
// cache to a later, legitimate read. The patterns are bound to the mounts by
// TestPayloadDisclosureRoutesAreNeverStored.
const (
	payloadGrantRoute  = "/api/root/payload-grants"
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
			case payloadGrantRoute, requestDetailRoute:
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
