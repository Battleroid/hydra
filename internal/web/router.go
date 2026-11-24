package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Route describes one registered route.
type Route struct {
	Pattern string
	Access  Access
	// MaxBody caps the request body; 0 uses DefaultMaxBody.
	MaxBody int64
}

// DefaultMaxBody bounds every request body that a route does not set itself.
const DefaultMaxBody = 1 << 20

// RouteOpt configures a route.
type RouteOpt func(*Route)

// Public allows anyone. Unsafe methods still need a CSRF token.
func Public() RouteOpt { return func(r *Route) { r.Access = AccessPublic } }

// Session requires the admin session (the UI).
func Session() RouteOpt { return func(r *Route) { r.Access = AccessSession } }

// API accepts a bearer token or the admin session.
func API() RouteOpt { return func(r *Route) { r.Access = AccessAPI } }

// MaxBody caps the request body at n bytes.
func MaxBody(n int64) RouteOpt { return func(r *Route) { r.MaxBody = n } }

// Router wraps http.ServeMux. Every route must declare its access level or
// registration panics, so a route can never be public by omission.
type Router struct {
	mux    *http.ServeMux
	routes []Route
	s      *Server
}

func newRouter(s *Server) *Router { return &Router{mux: http.NewServeMux(), s: s} }

// Routes lists what is registered (for tests and diagnostics).
func (rt *Router) Routes() []Route { return append([]Route(nil), rt.routes...) }

// Handle registers h for a Go 1.22 pattern such as "POST /api/v1/jobs".
func (rt *Router) Handle(pattern string, h http.HandlerFunc, opts ...RouteOpt) {
	route := Route{Pattern: pattern}
	for _, o := range opts {
		o(&route)
	}
	if route.Access == accessUnset {
		panic(fmt.Sprintf("web: route %q must declare access (Public, Session or API)", pattern))
	}
	rt.routes = append(rt.routes, route)
	rt.mux.Handle(pattern, rt.wrap(route, h))
}

func isUnsafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

func (rt *Router) wrap(route Route, h http.HandlerFunc) http.Handler {
	s := rt.s
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		max := route.MaxBody
		if max == 0 {
			max = DefaultMaxBody
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, max)
		}
		p, err := s.auth.authenticate(r, route.Access)
		if err != nil {
			s.denied(w, r, route.Access)
			return
		}
		// A bearer token is not ambient authority, so it needs no CSRF token.
		// Anything else that changes state does.
		if isUnsafe(r.Method) && (p == nil || p.Kind != "token") && !s.auth.csrfOK(r) {
			s.fail(w, r, http.StatusForbidden, "Your session token is missing or stale. Reload the page and try again.")
			return
		}
		h(w, r)
	})
}

// denied answers an unauthenticated request: the browser goes to the login
// page, htmx is told to, and API clients get 401 JSON.
func (s *Server) denied(w http.ResponseWriter, r *http.Request, acc Access) {
	if acc == AccessAPI && (strings.HasPrefix(r.URL.Path, "/api/") || r.Header.Get("Authorization") != "") {
		w.Header().Set("WWW-Authenticate", `Bearer realm="hydra"`)
		writeJSON(w, http.StatusUnauthorized, errBody("A valid API token is required."))
		return
	}
	next := r.URL.RequestURI()
	if r.Method != http.MethodGet || r.Header.Get("HX-Request") != "" {
		if hx := r.Header.Get("HX-Current-URL"); hx != "" {
			if u, err := url.Parse(hx); err == nil {
				next = u.RequestURI()
			}
		} else {
			next = "/"
		}
	}
	dest := "/login?next=" + url.QueryEscape(safeNext(next))
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", dest)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	s.fail(w, r, http.StatusUnauthorized, "Sign in first.")
}
