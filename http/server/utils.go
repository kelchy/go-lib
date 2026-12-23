package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/render"
)

// JSON - send a json response
func JSON(w http.ResponseWriter, r *http.Request, v interface{}) {
	render.JSON(w, r, v)
}

// URLParam - return value of a url parameter
func URLParam(r *http.Request, p string) string {
	return chi.URLParam(r, p)
}

// ClientIP returns the client IP for the request. By default it is the
// TCP peer address (RemoteAddr) only: forwarded headers such as
// X-Forwarded-For and X-Real-IP are never trusted, so the value cannot
// be spoofed by the client, and behind a reverse proxy it is the
// proxy's IP. When the app declares trusted proxies (Options.
// TrustedProxies), X-Forwarded-For is read on requests from those
// proxies and the first untrusted hop is the client IP. It returns ""
// when no valid client IP could be determined.
func ClientIP(r *http.Request) string {
	return middleware.GetClientIP(r.Context())
}
