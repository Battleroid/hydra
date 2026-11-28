package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Battleroid/hydra/internal/core"
)

// Proxy pool states, as ProxyInfo.State carries them.
const (
	ProxyUnchecked = "unchecked" // added, not yet checked
	ProxyHealthy   = "healthy"
	ProxyCooling   = "cooling" // failing; benched until CooldownUntil
	ProxyDead      = "dead"    // failed too often; rechecked rarely, evicted later
	ProxyDisabled  = "disabled"
)

// ProxyStats are the pool's tiles.
type ProxyStats struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Cooling   int `json:"cooling"`
	Dead      int `json:"dead"`
	Unchecked int `json:"unchecked"`
	Disabled  int `json:"disabled"`
	InUse     int `json:"inUse"` // leased by a running job
}

// ProxyInfo is one proxy's public record. It never carries credentials.
type ProxyInfo struct {
	ID            string     `json:"id"`
	Scheme        string     `json:"scheme"` // http | https | socks5 | socks5h; "" until detected
	Addr          string     `json:"addr"`   // host:port
	Auth          bool       `json:"auth"`   // has a username/password
	Source        string     `json:"source"` // "manual", "file", or the list URL
	State         string     `json:"state"`
	LatencyMS     int64      `json:"latencyMs"`
	Score         float64    `json:"score"` // 0..1, higher is leased first
	Successes     int64      `json:"successes"`
	Failures      int64      `json:"failures"`
	BytesPerSec   float64    `json:"bytesPerSec"`
	InUse         int        `json:"inUse"`
	LastError     string     `json:"lastError,omitempty"`
	LastChecked   *time.Time `json:"lastChecked,omitempty"`
	CooldownUntil *time.Time `json:"cooldownUntil,omitempty"`
}

// ProxySource is a free-list URL the pool fetches on a timer.
type ProxySource struct {
	URL       string     `json:"url"`
	Scheme    string     `json:"scheme,omitempty"` // scheme for bare ip:port lines; "" = detect
	FromEnv   bool       `json:"fromEnv,omitempty"`
	LastFetch *time.Time `json:"lastFetch,omitempty"`
	LastError string     `json:"lastError,omitempty"`
	Count     int        `json:"count"` // proxies in the pool from this source
}

// ProxyAddResult is what a paste or list fetch did.
type ProxyAddResult struct {
	Added     int `json:"added"`
	Duplicate int `json:"duplicate"`
	Invalid   int `json:"invalid"`
	Skipped   int `json:"skipped"` // the pool was full
}

// ---- routes ----

// proxyRoutes registers the Proxies page and /api/v1/proxies.
func (s *Server) proxyRoutes(rt *Router) {
	rt.Handle("GET /proxies", s.proxiesPage, Session())
	rt.Handle("POST /proxies/add", s.proxiesAdd, Session(), MaxBody(maxProxyPaste))
	rt.Handle("POST /proxies/check", s.proxiesCheckAll, Session())
	rt.Handle("POST /proxies/sources", s.proxiesSourceAdd, Session())
	rt.Handle("POST /proxies/sources/remove", s.proxiesSourceRemove, Session())
	rt.Handle("POST /proxies/sources/reload", s.proxiesSourceReload, Session())
	rt.Handle("POST /proxies/{id}/{action}", s.proxiesAction, Session())

	rt.Handle("GET /api/v1/proxies", s.apiProxies, API())
	rt.Handle("POST /api/v1/proxies", s.apiProxiesAdd, API(), MaxBody(maxProxyPaste))
	rt.Handle("POST /api/v1/proxies:check", s.apiProxiesCheck, API())
	rt.Handle("DELETE /api/v1/proxies/{id}", s.apiProxyDelete, API())
	rt.Handle("POST /api/v1/proxies/{id}/{action}", s.apiProxyAction, API())
	rt.Handle("GET /api/v1/proxies/sources", s.apiProxySources, API())
	rt.Handle("POST /api/v1/proxies/sources", s.apiProxySourceAdd, API())
	rt.Handle("DELETE /api/v1/proxies/sources", s.apiProxySourceRemove, API())
	rt.Handle("POST /api/v1/proxies/sources:reload", s.apiProxySourceReload, API())
}

const (
	maxProxyPaste  = 2 << 20 // a pasted list
	proxyPageSize  = 100
	errNoPool      = "The proxy pool is not available."
	proxiesBaseURL = "/proxies"
)

// ---- shared: filtering, sorting, redaction ----

// proxyFilter is what the table shows: a state ("inuse", or "" for all),
// free text, the sort key and its direction.
type proxyFilter struct {
	State, Q, Sort, Dir string
}

var proxyStates = []string{ProxyHealthy, ProxyCooling, ProxyDead, ProxyUnchecked, ProxyDisabled}

// proxySorts are the sortable columns with their natural direction.
var proxySorts = map[string]string{
	"score": "desc", "latency": "asc", "addr": "asc", "state": "asc",
	"successes": "desc", "failures": "desc", "source": "asc", "checked": "desc",
}

func parseProxyFilter(q url.Values) proxyFilter {
	f := proxyFilter{State: strings.ToLower(strings.TrimSpace(q.Get("state"))), Q: strings.TrimSpace(q.Get("q")),
		Sort: strings.ToLower(q.Get("sort")), Dir: strings.ToLower(q.Get("dir"))}
	if f.State != "inuse" && !slices.Contains(proxyStates, f.State) {
		f.State = ""
	}
	if len(f.Q) > 200 {
		f.Q = f.Q[:200]
	}
	if _, ok := proxySorts[f.Sort]; !ok {
		f.Sort = "score"
	}
	if f.Dir != "asc" && f.Dir != "desc" {
		f.Dir = proxySorts[f.Sort]
	}
	return f
}

func (f proxyFilter) match(p ProxyInfo) bool {
	switch {
	case f.State == "inuse" && p.InUse == 0:
		return false
	case f.State != "" && f.State != "inuse" && p.State != f.State:
		return false
	}
	if f.Q == "" {
		return true
	}
	q := strings.ToLower(f.Q)
	for _, v := range []string{p.Addr, p.Scheme, p.Source, p.LastError, p.ID, p.State} {
		if strings.Contains(strings.ToLower(v), q) {
			return true
		}
	}
	return false
}

// apply filters and sorts. Unmeasured latency sorts last either way; ties
// fall back to the address so the order is stable between reloads.
func (f proxyFilter) apply(list []ProxyInfo) []ProxyInfo {
	out := make([]ProxyInfo, 0, len(list))
	for _, p := range list {
		if f.match(p) {
			out = append(out, p)
		}
	}
	cmp := func(a, b ProxyInfo) int {
		switch f.Sort {
		case "latency":
			return cmpInt(a.LatencyMS, b.LatencyMS)
		case "addr":
			return strings.Compare(a.Addr, b.Addr)
		case "state":
			return strings.Compare(a.State, b.State)
		case "successes":
			return cmpInt(a.Successes, b.Successes)
		case "failures":
			return cmpInt(a.Failures, b.Failures)
		case "source":
			return strings.Compare(a.Source, b.Source)
		case "checked":
			return when(a.LastChecked).Compare(when(b.LastChecked))
		}
		switch {
		case a.Score < b.Score:
			return -1
		case a.Score > b.Score:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b ProxyInfo) int {
		if f.Sort == "latency" && (a.LatencyMS == 0) != (b.LatencyMS == 0) {
			if a.LatencyMS == 0 {
				return 1
			}
			return -1
		}
		c := cmp(a, b)
		if f.Dir == "desc" {
			c = -c
		}
		if c == 0 {
			c = strings.Compare(a.Addr, b.Addr)
		}
		return c
	})
	return out
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// urlCreds matches the user:password@ part of a URL anywhere in a text.
var urlCreds = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@:]+:[^\s/@]*@`)

// redactCreds blanks URL passwords in what the pool reports (errors, list
// URLs), so neither the page nor the API ever carries one.
func redactCreds(s string) string { return urlCreds.ReplaceAllString(s, "${1}…@") }

func redactProxyInfo(p ProxyInfo) ProxyInfo {
	p.Source = redactCreds(p.Source)
	p.LastError = redactCreds(p.LastError)
	return p
}

func redactSource(src ProxySource) ProxySource {
	src.URL = redactCreds(src.URL)
	src.LastError = redactCreds(src.LastError)
	return src
}

// sourceURL maps a list URL as shown (perhaps redacted) back to the stored one.
func (s *Server) sourceURL(r *http.Request, shown string) (string, error) {
	shown = strings.TrimSpace(shown)
	if shown == "" {
		return "", fmt.Errorf("%w: give the list URL", core.ErrInvalid)
	}
	list, err := s.d.Proxies.Sources(r.Context())
	if err != nil {
		return "", err
	}
	for _, src := range list {
		if src.URL == shown {
			return src.URL, nil
		}
	}
	for _, src := range list {
		if redactCreds(src.URL) == shown {
			return src.URL, nil
		}
	}
	return shown, nil // the pool decides: ErrNotFound
}

// addSummary is the flash for a paste.
func addSummary(res ProxyAddResult) (status, title, body string) {
	var parts []string
	if res.Duplicate > 0 {
		parts = append(parts, fmt.Sprintf("%d already in the pool", res.Duplicate))
	}
	if res.Invalid > 0 {
		parts = append(parts, fmt.Sprintf("%d %s not understood", res.Invalid, plural(res.Invalid, "line", "lines")))
	}
	if res.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped because the pool is full", res.Skipped))
	}
	status = "ok"
	if res.Added == 0 {
		status = "warn"
	}
	title = fmt.Sprintf("Added %d %s", res.Added, plural(res.Added, "proxy", "proxies"))
	body = strings.Join(parts, " · ")
	if res.Added > 0 {
		if body != "" {
			body += ". "
		}
		body += "They are checked before any job uses them."
	}
	return status, title, body
}

// ---- the page ----

type proxyRow struct {
	ProxyInfo
	PathID   string // ID escaped for a URL path segment
	Tone     string // badge status
	Latency  string
	ScorePct int
	Rate     string
}

type proxySortCol struct {
	Key, Label, Href, AriaSort, Class string
}

type proxyOption struct{ Value, Label string }

// proxyTab is one section of the page: the table, the paste box, the lists.
// Each is a link to ?tab=, so it works without script and survives the
// redirect after a form.
type proxyTab struct {
	Key, Label, Href string
	Count            int // shown beside the label when Counted
	Counted          bool
	Selected         bool
}

type proxiesData struct {
	Available bool
	Paused    bool // the pool exists but is switched off in Settings
	Stats     ProxyStats
	Sources   []ProxySource
	Rows      []proxyRow
	All       int // proxies in the pool
	Total     int // proxies matching the filter
	Page      int
	Pages     int
	From, To  int
	PagerHref string
	Filter    proxyFilter
	Filtered  bool
	States    []proxyOption
	SortOpts  []proxyOption // the same orders as the column headers, plus the ones that have no column
	NeedDir   bool          // the direction is not the sort's natural one, so the filter form carries it
	Cols      []proxySortCol
	Tab       string // proxies | add | lists
	Tabs      []proxyTab
	Back      string // this view's URL, for the actions to return to
	ListsBack string // where list actions return to: the Lists tab
	TableBack string // where adding proxies returns to: the table, to see them arrive
}

func proxyTone(state string) string {
	switch state {
	case ProxyHealthy:
		return "ok"
	case ProxyCooling:
		return "warn"
	case ProxyDead:
		return "down"
	case ProxyDisabled:
		return "paused"
	}
	return "unknown"
}

func newProxyRow(p ProxyInfo) proxyRow {
	r := proxyRow{ProxyInfo: redactProxyInfo(p), PathID: url.PathEscape(p.ID), Tone: proxyTone(p.State), Latency: "—", Rate: HumanRate(p.BytesPerSec)}
	if p.LatencyMS > 0 {
		r.Latency = strconv.FormatInt(p.LatencyMS, 10) + " ms"
	}
	r.ScorePct = int(min(max(p.Score, 0), 1)*100 + 0.5)
	return r
}

// values is the filter as a query (defaults left out).
func (f proxyFilter) values() url.Values {
	v := url.Values{}
	if f.State != "" {
		v.Set("state", f.State)
	}
	if f.Q != "" {
		v.Set("q", f.Q)
	}
	if f.Sort != "score" || f.Dir != proxySorts["score"] {
		v.Set("sort", f.Sort)
		v.Set("dir", f.Dir)
	}
	return v
}

// proxyTabs are the sections in page order.
var proxyTabs = []struct{ key, label string }{{"proxies", "Proxies"}, {"add", "Add proxies"}, {"lists", "Lists"}}

// parseProxyTab is the ?tab= value; anything else is the table.
func parseProxyTab(q url.Values) string {
	if t := q.Get("tab"); t == "add" || t == "lists" {
		return t
	}
	return "proxies"
}

// tabURL is the page for a section, keeping the table's filter and order.
func (f proxyFilter) tabURL(tab string) string {
	v := f.values()
	if tab != "proxies" {
		v.Set("tab", tab)
	}
	if enc := v.Encode(); enc != "" {
		return proxiesBaseURL + "?" + enc
	}
	return proxiesBaseURL
}

func (s *Server) proxiesData(r *http.Request) (proxiesData, error) {
	f := parseProxyFilter(r.URL.Query())
	d := proxiesData{Filter: f, Page: pageNum(r), Filtered: f.State != "" || f.Q != "", Back: proxiesBaseURL, Tab: parseProxyTab(r.URL.Query())}
	d.NeedDir = f.Dir != proxySorts[f.Sort]
	if s.d.Settings != nil {
		for _, sf := range s.d.Settings.Fields(r.Context()) {
			if sf.Key == "pool.enabled" && sf.Value == "off" {
				d.Paused = true
			}
		}
	}
	d.Back = f.tabURL(d.Tab)
	d.ListsBack = f.tabURL("lists")
	d.TableBack = f.tabURL("proxies")
	if enc := f.values().Encode(); enc != "" {
		d.PagerHref = proxiesBaseURL + "?" + enc + "&page="
	} else {
		d.PagerHref = proxiesBaseURL + "?page="
	}
	d.States = []proxyOption{{"", "all states"}, {ProxyHealthy, "healthy"}, {ProxyCooling, "cooling"}, {ProxyDead, "dead"},
		{ProxyUnchecked, "unchecked"}, {ProxyDisabled, "disabled"}, {"inuse", "in use"}}
	d.SortOpts = []proxyOption{{"score", "Best score"}, {"latency", "Fastest"}, {"addr", "Address"}, {"state", "State"},
		{"checked", "Last checked"}, {"successes", "Most successes"}, {"failures", "Most failures"}, {"source", "Source"}}
	// Source, success and failure counts live in each row's details; the
	// columns are what you scan by.
	for _, c := range []struct{ key, label, class string }{
		{"addr", "Proxy", ""}, {"state", "State", ""}, {"latency", "Latency", "pb-num"}, {"score", "Score", "pb-num"},
		{"checked", "Last checked", ""},
	} {
		col := proxySortCol{Key: c.key, Label: c.label, Class: c.class, AriaSort: "none"}
		nf := f
		nf.Sort, nf.Dir = c.key, proxySorts[c.key]
		if f.Sort == c.key {
			col.AriaSort = map[string]string{"asc": "ascending", "desc": "descending"}[f.Dir]
			nf.Dir = map[string]string{"asc": "desc", "desc": "asc"}[f.Dir]
		}
		v := nf.values()
		v.Set("sort", nf.Sort)
		v.Set("dir", nf.Dir)
		col.Href = proxiesBaseURL + "?" + v.Encode()
		d.Cols = append(d.Cols, col)
	}
	if s.d.Proxies == nil {
		return d, nil
	}
	d.Available = true
	for _, t := range proxyTabs {
		tab := proxyTab{Key: t.key, Label: t.label, Href: f.tabURL(t.key), Selected: d.Tab == t.key}
		d.Tabs = append(d.Tabs, tab)
	}
	ctx := r.Context()
	var err error
	if d.Stats, err = s.d.Proxies.Stats(ctx); err != nil {
		return d, err
	}
	srcs, err := s.d.Proxies.Sources(ctx)
	if err != nil {
		return d, err
	}
	for _, src := range srcs {
		d.Sources = append(d.Sources, redactSource(src))
	}
	list, err := s.d.Proxies.List(ctx)
	if err != nil {
		return d, err
	}
	d.All = len(list)
	for i := range d.Tabs {
		switch d.Tabs[i].Key {
		case "proxies":
			d.Tabs[i].Count, d.Tabs[i].Counted = d.All, true
		case "lists":
			d.Tabs[i].Count, d.Tabs[i].Counted = len(d.Sources), true
		}
	}
	shown := f.apply(list)
	d.Total = len(shown)
	d.Pages = max((d.Total+proxyPageSize-1)/proxyPageSize, 1)
	d.Page = min(d.Page, d.Pages)
	from := (d.Page - 1) * proxyPageSize
	to := min(from+proxyPageSize, d.Total)
	for _, p := range shown[from:to] {
		d.Rows = append(d.Rows, newProxyRow(p))
	}
	if to > from {
		d.From, d.To = from+1, to
	}
	return d, nil
}

func (s *Server) proxiesPage(w http.ResponseWriter, r *http.Request) {
	d, err := s.proxiesData(r)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	s.rd.Page(w, r, http.StatusOK, "proxies/index", Page{Title: "Proxies", Scripts: []string{"js/proxies.js"}, Data: d})
}

// proxiesBack is where a form action returns to: the view it came from.
func proxiesBack(r *http.Request) string {
	b := r.PostFormValue("back")
	if b == proxiesBaseURL || (strings.HasPrefix(b, proxiesBaseURL+"?") && !strings.ContainsAny(b, "\r\n\\")) {
		return b
	}
	return proxiesBaseURL
}

// proxiesForm parses the form and checks there is a pool; false means it has answered.
func (s *Server) proxiesForm(w http.ResponseWriter, r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return false
	}
	if s.d.Proxies == nil {
		s.fail(w, r, http.StatusNotFound, errNoPool)
		return false
	}
	return true
}

// proxiesResult flashes an action's outcome and goes back.
func (s *Server) proxiesResult(w http.ResponseWriter, r *http.Request, err error, okTitle, okBody string) {
	back := proxiesBack(r)
	if err != nil {
		code, msg := statusFor(err)
		if code == http.StatusInternalServerError {
			s.log.Error("proxies action", "route", r.Pattern, "err", err)
		}
		if errors.Is(err, core.ErrNotFound) {
			msg = "That proxy or list is already gone."
		}
		s.flashTo(w, r, back, "down", "That did not work", msg)
		return
	}
	s.flashTo(w, r, back, "ok", okTitle, okBody)
}

func (s *Server) proxiesAdd(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	text := r.PostFormValue("text")
	if strings.TrimSpace(text) == "" {
		s.flashTo(w, r, proxiesBack(r), "warn", "Nothing to add", "Paste one proxy per line, such as 203.0.113.50:8080 or socks5://user:pass@host:1080.")
		return
	}
	res, err := s.d.Proxies.Add(r.Context(), text)
	if err != nil {
		s.proxiesResult(w, r, err, "", "")
		return
	}
	st, title, body := addSummary(res)
	s.flashTo(w, r, proxiesBack(r), st, title, body)
}

func (s *Server) proxiesCheckAll(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	ids := r.PostForm["id"]
	title := "Checking every proxy"
	if len(ids) > 0 {
		title = fmt.Sprintf("Checking %d %s", len(ids), plural(len(ids), "proxy", "proxies"))
	}
	s.proxiesResult(w, r, s.d.Proxies.Check(r.Context(), ids), title, "Results come in as the checks finish; reload to see them.")
}

func (s *Server) proxiesSourceAdd(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	u := strings.TrimSpace(r.PostFormValue("url"))
	if u == "" {
		s.flashTo(w, r, proxiesBack(r), "warn", "No list URL given", "")
		return
	}
	s.proxiesResult(w, r, s.d.Proxies.AddSource(r.Context(), u), "List added", "It is fetched now and then on a timer. Its proxies are checked before any job uses them.")
}

func (s *Server) proxiesSourceRemove(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	u, err := s.sourceURL(r, r.PostFormValue("url"))
	if err == nil {
		err = s.d.Proxies.RemoveSource(r.Context(), u)
	}
	s.proxiesResult(w, r, err, "List removed", "Proxies that only it supplied left the pool.")
}

// proxyAction runs one row verb and names what it did.
func (s *Server) proxyAction(r *http.Request, id, action string) (string, error) {
	ctx := r.Context()
	switch action {
	case "check":
		return "Check queued", s.d.Proxies.Check(ctx, []string{id})
	case "disable":
		return "Proxy disabled", s.d.Proxies.SetDisabled(ctx, id, true)
	case "enable":
		return "Proxy enabled", s.d.Proxies.SetDisabled(ctx, id, false)
	case "delete":
		return "Proxy deleted", s.d.Proxies.Delete(ctx, []string{id})
	}
	return "", fmt.Errorf("%w: unknown action %q", core.ErrNotFound, action)
}

func (s *Server) proxiesAction(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	title, err := s.proxyAction(r, r.PathValue("id"), r.PathValue("action"))
	s.proxiesResult(w, r, err, title, "")
}

// ---- JSON API ----

func (s *Server) apiNoPool(w http.ResponseWriter) bool {
	if s.d.Proxies == nil {
		writeJSON(w, http.StatusNotFound, errBody(errNoPool))
		return true
	}
	return false
}

// apiProxies is GET /api/v1/proxies: the tiles and the proxies, filtered and
// sorted by the same state, q, sort and dir parameters as the page.
func (s *Server) apiProxies(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	st, err := s.d.Proxies.Stats(r.Context())
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	list, err := s.d.Proxies.List(r.Context())
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	shown := parseProxyFilter(r.URL.Query()).apply(list)
	out := make([]ProxyInfo, len(shown))
	for i, p := range shown {
		out[i] = redactProxyInfo(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": st, "proxies": out, "total": len(out)})
}

// proxiesBody is POST /api/v1/proxies: pasted text, a list, or both.
type proxiesBody struct {
	Text    string   `json:"text"`
	Proxies []string `json:"proxies"`
}

func (s *Server) apiProxiesAdd(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	var b proxiesBody
	if err := decodeBody(w, r, &b); err != nil {
		s.apiErr(w, r, err)
		return
	}
	text := strings.TrimSpace(strings.Join(append([]string{b.Text}, b.Proxies...), "\n"))
	if text == "" {
		s.apiErr(w, r, fmt.Errorf("%w: give text (one proxy per line) or proxies (a list)", core.ErrInvalid))
		return
	}
	res, err := s.d.Proxies.Add(r.Context(), text)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// checkBody is the optional body of POST /api/v1/proxies:check; no ids
// (or no body) checks every proxy.
type checkBody struct {
	IDs []string `json:"ids"`
}

func (s *Server) apiProxiesCheck(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	var b checkBody
	if r.ContentLength > 0 {
		if err := decodeBody(w, r, &b); err != nil {
			s.apiErr(w, r, err)
			return
		}
	}
	if err := s.d.Proxies.Check(r.Context(), b.IDs); err != nil {
		s.apiErr(w, r, err)
		return
	}
	ids := b.IDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"all": len(b.IDs) == 0, "ids": ids})
}

func (s *Server) apiProxyDelete(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	if err := s.d.Proxies.Delete(r.Context(), []string{r.PathValue("id")}); err != nil {
		s.apiErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiProxyAction(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	switch action := r.PathValue("action"); action {
	case "check", "disable", "enable":
		if _, err := s.proxyAction(r, r.PathValue("id"), action); err != nil {
			s.apiErr(w, r, err)
			return
		}
	default:
		s.apiErr(w, r, fmt.Errorf("%w: unknown action %q", core.ErrNotFound, action))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeSources(w http.ResponseWriter, r *http.Request, status int) {
	list, err := s.d.Proxies.Sources(r.Context())
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	out := make([]ProxySource, len(list))
	for i, src := range list {
		out[i] = redactSource(src)
	}
	writeJSON(w, status, map[string]any{"sources": out})
}

func (s *Server) apiProxySources(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	s.writeSources(w, r, http.StatusOK)
}

type sourceBody struct {
	URL string `json:"url"`
}

func (s *Server) apiProxySourceAdd(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	var b sourceBody
	if err := decodeBody(w, r, &b); err != nil {
		s.apiErr(w, r, err)
		return
	}
	u := strings.TrimSpace(b.URL)
	if u == "" {
		s.apiErr(w, r, fmt.Errorf("%w: url is required", core.ErrInvalid))
		return
	}
	if err := s.d.Proxies.AddSource(r.Context(), u); err != nil {
		s.apiErr(w, r, err)
		return
	}
	s.writeSources(w, r, http.StatusCreated)
}

func (s *Server) apiProxySourceRemove(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	u, err := s.sourceURL(r, r.URL.Query().Get("url"))
	if err == nil {
		err = s.d.Proxies.RemoveSource(r.Context(), u)
	}
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// proxiesSourceReload fetches one list again now, or every list when no url
// is given: proxies it could not add before (the pool was full, say, before
// its cap was raised) get another chance.
func (s *Server) proxiesSourceReload(w http.ResponseWriter, r *http.Request) {
	if !s.proxiesForm(w, r) {
		return
	}
	shown := strings.TrimSpace(r.PostFormValue("url"))
	if shown == "" {
		s.proxiesResult(w, r, s.d.Proxies.ReloadSource(r.Context(), ""), "Reloading every list",
			"Each one is fetched again now. New proxies are checked before any job uses them.")
		return
	}
	u, err := s.sourceURL(r, shown)
	if err == nil {
		err = s.d.Proxies.ReloadSource(r.Context(), u)
	}
	s.proxiesResult(w, r, err, "Reloading the list", "It is fetched again now. New proxies are checked before any job uses them.")
}

// apiProxySourceReload is POST /api/v1/proxies/sources:reload[?url=...].
func (s *Server) apiProxySourceReload(w http.ResponseWriter, r *http.Request) {
	if s.apiNoPool(w) {
		return
	}
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	var err error
	if u != "" {
		u, err = s.sourceURL(r, u)
	}
	if err == nil {
		err = s.d.Proxies.ReloadSource(r.Context(), u)
	}
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
