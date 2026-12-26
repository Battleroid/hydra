// Package web is the HTTP layer and web UI of hydra: the login, the pages
// (queue, job detail, library, rules, settings), the JSON API under /api/v1,
// and the Server-Sent Events stream that keeps the pages live.
//
// The package talks to the rest of the app only through the interfaces in
// service.go. Every route declares who may call it (Public, Session or API)
// or registration panics; the UI authenticates with one admin password and a
// signed session cookie, API clients with bearer tokens.
package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SiteName is the product name in the header and titles.
const SiteName = "hydra"

// Server is the web handler. It serves HTTP and owns the event stream; call
// Shutdown before http.Server.Shutdown so open streams end instead of holding
// the shutdown for up to StreamLimits.MaxAge.
type Server struct {
	d      Deps
	log    *slog.Logger
	assets *Assets
	rd     *Renderer
	auth   *authn
	router *Router
	h      http.Handler

	broker *broker
	limits StreamLimits
	cancel func()
	wg     sync.WaitGroup

	userscript []byte
	publicURL  *url.URL
	now        func() time.Time
}

// New builds the web handler. The returned handler also implements
// interface{ Shutdown() } (see Server).
func New(d Deps) (http.Handler, error) {
	s, err := NewServer(d)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// NewServer is New with the concrete type, for callers that want Shutdown
// without a type assertion.
func NewServer(d Deps) (*Server, error) {
	return NewServerWithLimits(d, StreamLimits{})
}

// NewServerWithLimits is NewServer with the stream limits set (tests shorten the
// heartbeat and the maximum age).
func NewServerWithLimits(d Deps, lim StreamLimits) (*Server, error) {
	switch {
	case d.Jobs == nil, d.Rules == nil, d.Library == nil, d.Tokens == nil, d.System == nil:
		return nil, errors.New("web: Deps.Jobs, Rules, Library, Tokens and System are all required")
	case len(d.SessionKey) < MinKeyLen:
		return nil, fmt.Errorf("web: Deps.SessionKey must be at least %d bytes", MinKeyLen)
	}
	var pub *url.URL
	if d.PublicURL != "" {
		u, err := url.Parse(d.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.ContainsAny(d.PublicURL, "'\"`\\<> \r\n\t") {
			return nil, fmt.Errorf("web: Deps.PublicURL %q is not an http(s) origin", d.PublicURL)
		}
		pub = u
	}
	assets, err := NewAssets()
	if err != nil {
		return nil, err
	}
	log := slog.Default().With("pkg", "web")
	s := &Server{
		d: d, log: log, assets: assets, publicURL: pub, userscript: d.Userscript,
		limits: lim.withDefaults(), now: time.Now, broker: newBroker(),
	}
	s.broker.every = s.limits.ProgressEvery
	s.auth = newAuthn(d.SessionKey, d.AdminPassword, pub, d.Tokens)
	s.rd, err = NewRenderer(assets, Site{Name: SiteName}, log)
	if err != nil {
		return nil, err
	}
	s.rd.s = s
	s.router = newRouter(s)
	s.routes()
	s.h = recoverer(log)(securityHeaders(pub != nil && pub.Scheme == "https")(s.router.mux))

	events, cancelSub := d.Jobs.Subscribe()
	s.cancel = cancelSub
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.broker.pump(events, s.now)
	}()
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.h.ServeHTTP(w, r) }

// Shutdown ends every open event stream and stops listening to the queue. It
// is safe to call more than once.
func (s *Server) Shutdown() {
	s.cancel()
	s.broker.shutdown()
	s.wg.Wait()
}

// Routes lists the registered routes with their access level.
func (s *Server) Routes() []Route { return s.router.Routes() }

func (s *Server) routes() {
	rt := s.router
	// Public
	rt.Handle("GET /healthz", s.healthz, Public())
	rt.Handle("GET /static/", s.assets.Handler().ServeHTTP, Public())
	rt.Handle("GET /userscript/hydra.user.js", s.serveUserscript, Public())
	rt.Handle("GET /login", s.loginPage, Public())
	rt.Handle("POST /login", s.loginSubmit, Public())
	rt.Handle("POST /logout", s.logout, Public())

	// UI pages and fragments
	rt.Handle("GET /{$}", s.queuePage, Session())
	rt.Handle("GET /fragments/stats", s.statsFragment, Session())
	rt.Handle("POST /jobs", s.uiSubmit, Session())
	rt.Handle("POST /jobs/bulk", s.uiBulk, Session())
	rt.Handle("GET /jobs/{id}", s.jobPage, Session())
	rt.Handle("GET /jobs/{id}/parts", s.jobPartsFragment, Session())
	rt.Handle("GET /jobs/{id}/info", s.jobInfoFragment, Session())
	rt.Handle("GET /jobs/{id}/row", s.jobRowFragment, Session())
	rt.Handle("GET /jobs/{id}/player", s.jobPlayerFragment, Session())
	rt.Handle("GET /jobs/{id}/pieces", s.jobPieces, Session())
	rt.Handle("POST /jobs/{id}/{action}", s.uiJobAction, Session())
	rt.Handle("GET /events", s.events, Session())

	rt.Handle("GET /library", s.libraryPage, Session())
	rt.Handle("GET /library/folder", s.libraryFolder, Session())
	rt.Handle("GET /library/tree", s.libraryTree, Session())
	rt.Handle("GET /library/tally", s.libraryTally, Session())
	rt.Handle("POST /library/move", s.libraryMove, Session())
	rt.Handle("POST /library/delete", s.libraryDelete, Session())

	rt.Handle("GET /rules", s.rulesPage, Session())
	rt.Handle("POST /rules", s.rulesSave, Session())
	rt.Handle("POST /rules/preview", s.rulesPreview, Session())

	rt.Handle("GET /settings", s.settingsPage, Session())
	rt.Handle("POST /settings/tokens", s.tokenCreate, Session())
	rt.Handle("POST /settings/tokens/{id}/revoke", s.tokenRevoke, Session())
	rt.Handle("POST /settings/runtime", s.settingsRuntimeSave, Session())

	// Library files: the UI's player and downloads, and API clients.
	rt.Handle("GET /library/raw/{path...}", s.serveRaw, API())

	// JSON API
	rt.Handle("POST /api/v1/jobs", s.apiSubmit, API(), MaxBody(maxJobBody))
	rt.Handle("POST /api/v1/jobs:batch", s.apiSubmitBatch, API(), MaxBody(maxBatchBody))
	rt.Handle("GET /api/v1/jobs", s.apiList, API())
	rt.Handle("GET /api/v1/jobs/{id}", s.apiGet, API())
	rt.Handle("GET /api/v1/jobs/{id}/attempts", s.apiAttempts, API())
	rt.Handle("GET /api/v1/jobs/{id}/logs", s.apiLogs, API())
	rt.Handle("GET /api/v1/jobs/{id}/pieces", s.jobPieces, API())
	rt.Handle("POST /api/v1/jobs/{id}/{action}", s.apiAction, API())
	rt.Handle("DELETE /api/v1/jobs/{id}", s.apiDelete, API())
	rt.Handle("POST /api/v1/rules/test", s.apiRuleTest, API(), MaxBody(maxRulesText+4096))
	rt.Handle("GET /api/v1/events", s.events, API())
	rt.Handle("GET /api/v1/settings", s.apiSettingsGet, API())
	rt.Handle("PUT /api/v1/settings", s.apiSettingsPut, API())

	s.proxyRoutes(rt)
	rt.Handle("GET /", s.notFound, Public())
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.fail(w, r, http.StatusNotFound, "There is nothing at this address.")
}

type errorData struct {
	Code  int
	Title string
	Body  string
}

// fail answers with an error page, or API JSON under /api/.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, status, errBody(msg))
		return
	}
	title := http.StatusText(status)
	switch status {
	case http.StatusNotFound:
		title = "Not found"
		if msg == notFoundMsg { // the title already says that much
			msg = "It may have been deleted or moved, or the address is wrong."
		}
	case http.StatusForbidden:
		title = "Request refused"
	case http.StatusTooManyRequests:
		title = "Slow down"
	}
	s.rd.Page(w, r, status, "core/error", Page{Title: title, Data: errorData{Code: status, Title: title, Body: msg}})
}

// pageErr renders the error page for a service error.
func (s *Server) pageErr(w http.ResponseWriter, r *http.Request, err error) {
	code, msg := statusFor(err)
	if code == http.StatusInternalServerError {
		s.log.Error("page error", "method", r.Method, "route", r.Pattern, "err", err)
	}
	s.fail(w, r, code, msg)
}

// serveUserscript serves the userscript with the server's address filled in.
func (s *Server) serveUserscript(w http.ResponseWriter, r *http.Request) {
	base := ""
	if s.publicURL != nil {
		base = strings.TrimRight(s.publicURL.String(), "/")
	} else if r.Host != "" && !strings.ContainsAny(r.Host, "'\"`\\<> \r\n\t") {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	body := strings.ReplaceAll(string(s.userscript), "{{SERVER_URL}}", base)
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Disposition", `inline; filename="hydra.user.js"`)
	_, _ = w.Write([]byte(body))
}
