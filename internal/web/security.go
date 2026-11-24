package web

import (
	"log/slog"
	"net/http"
	"runtime/debug"
)

// appCSP is the policy for every page. Nothing inline runs: scripts, styles
// and handlers all come from /static, and dynamic sizes go through the kit's
// data-vars / data-value hooks (set from script, which the CSSOM allows).
const appCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

// Files served from the library get one of two policies. Media the players
// show (an allowlist of extensions, served with their exact type and nosniff)
// is inline and cannot run script. Everything else is sent as an attachment
// with a sandbox policy as well, so even an HTML file somebody downloaded cannot
// run script or read cookies if it is opened directly. (Inline media is not
// sandboxed: a sandboxed media document has an opaque origin and could not
// load its own file.)
const (
	rawInlineCSP     = "default-src 'none'; media-src 'self'; img-src 'self'; style-src 'unsafe-inline'"
	rawAttachmentCSP = "sandbox; default-src 'none'"
)

// securityHeaders sets the headers every response carries. Handlers that
// serve user content replace the CSP (see serveRaw).
func securityHeaders(https bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Security-Policy", appCSP)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "same-origin")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
			if https {
				h.Set("Strict-Transport-Security", "max-age=31536000")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// recoverer turns a handler panic into a generic 500; the detail goes to the
// log only.
func recoverer(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					if v == http.ErrAbortHandler { //nolint:errorlint // sentinel panic value, not an error chain
						panic(v)
					}
					log.Error("panic in handler", "panic", v, "stack", string(debug.Stack()))
					http.Error(w, "internal error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
