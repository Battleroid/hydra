package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/web"
)

// fakeProxies records every call and serves a fixed pool.
type fakeProxies struct {
	mu       sync.Mutex
	list     []web.ProxyInfo
	sources  []web.ProxySource
	added    []string
	deleted  [][]string
	disabled map[string]bool
	checked  [][]string
	srcAdded []string
	srcGone  []string
	reloaded []string
}

func newFakeProxies() *fakeProxies {
	now := time.Now().Add(-time.Minute)
	cool := time.Now().Add(time.Hour)
	f := &fakeProxies{disabled: map[string]bool{}}
	f.list = []web.ProxyInfo{
		{ID: "p1", Scheme: "http", Addr: "203.0.113.7:8080", Source: "manual", State: web.ProxyHealthy, LatencyMS: 120, Score: 0.91, Successes: 40, Failures: 2, InUse: 1, LastChecked: &now},
		{ID: "p2", Scheme: "socks5", Addr: "198.51.100.4:1080", Auth: true, Source: "https://lists.test/socks5.txt", State: web.ProxyCooling, LatencyMS: 800, Score: 0.42, Successes: 3, Failures: 5, CooldownUntil: &cool,
			LastError: "dial socks5://bob:secret-pass@198.51.100.4:1080: connection refused"},
		{ID: "p3", Scheme: "", Addr: "192.0.2.9:3128", Source: "file", State: web.ProxyDead, Score: 0.05, Failures: 9, LastError: "TLS handshake timeout"},
		{ID: "p4", Scheme: "http", Addr: "192.0.2.10:80", Source: "manual", State: web.ProxyDisabled, Score: 0.7},
		{ID: "p5", Scheme: "https", Addr: "192.0.2.11:443", Source: "manual", State: web.ProxyUnchecked},
	}
	f.sources = []web.ProxySource{
		{URL: "https://lists.test/http.txt", FromEnv: true, Count: 2, LastFetch: &now},
		{URL: "https://alice:secret-pass@lists.test/socks5.txt", Scheme: "socks5", Count: 1, LastFetch: &now, LastError: "fetch https://alice:secret-pass@lists.test/socks5.txt: 503"},
	}
	return f
}

func (f *fakeProxies) Stats(context.Context) (web.ProxyStats, error) {
	return web.ProxyStats{Total: 5, Healthy: 1, Cooling: 1, Dead: 1, Unchecked: 1, Disabled: 1, InUse: 1}, nil
}

func (f *fakeProxies) List(context.Context) ([]web.ProxyInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.list), nil
}

func (f *fakeProxies) Add(_ context.Context, text string) (web.ProxyAddResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(text, "explode") {
		return web.ProxyAddResult{}, fmt.Errorf("%w: line 1: not a proxy", core.ErrInvalid)
	}
	f.added = append(f.added, text)
	return web.ProxyAddResult{Added: 2, Duplicate: 1, Invalid: 1}, nil
}

func (f *fakeProxies) find(id string) bool {
	for _, p := range f.list {
		if p.ID == id {
			return true
		}
	}
	return false
}

func (f *fakeProxies) Delete(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if !f.find(id) {
			return core.ErrNotFound
		}
	}
	f.deleted = append(f.deleted, ids)
	return nil
}

func (f *fakeProxies) SetDisabled(_ context.Context, id string, v bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.find(id) {
		return core.ErrNotFound
	}
	f.disabled[id] = v
	return nil
}

func (f *fakeProxies) Check(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, ids)
	return nil
}

func (f *fakeProxies) Sources(context.Context) ([]web.ProxySource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sources), nil
}

func (f *fakeProxies) AddSource(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(u, "http") && !strings.Contains(u, "=http") {
		return fmt.Errorf("%w: %q is not an http(s) URL", core.ErrInvalid, u)
	}
	f.srcAdded = append(f.srcAdded, u)
	return nil
}

func (f *fakeProxies) RemoveSource(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sources {
		if s.URL == u {
			if s.FromEnv {
				return fmt.Errorf("%w: set in HYDRA_POOL_SOURCES", core.ErrInvalid)
			}
			f.srcGone = append(f.srcGone, u)
			return nil
		}
	}
	return core.ErrNotFound
}

func proxyEnv(t *testing.T) (*env, *fakeProxies) {
	fp := newFakeProxies()
	return newEnv(t, func(d *web.Deps) { d.Proxies = fp }), fp
}

func TestProxiesPage(t *testing.T) {
	e, _ := proxyEnv(t)
	if res, _ := e.get("/proxies", nil); res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/login") {
		t.Fatalf("no session: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	e.login()
	res, body := e.get("/proxies", nil)
	if res.StatusCode != 200 {
		t.Fatalf("GET /proxies: %d", res.StatusCode)
	}
	mustContain(t, "page", body,
		`href="/proxies" aria-current="page"`, // the nav entry
		`data-stat="healthy">1<`, `data-stat="inuse">1<`,
		"203.0.113.7:8080", "198.51.100.4:1080", "120 ms", "91%",
		`data-status="ok"`, `data-status="warn"`, `data-status="down"`,
		"https://lists.test/http.txt", "from environment", "set in HYDRA_POOL_SOURCES",
		`action="/proxies/add"`, `action="/proxies/sources"`, `action="/proxies/check"`,
		`action="/proxies/p1/check"`, `/proxies/p1/disable`, `/proxies/p4/enable`, `/proxies/p1/delete`,
		`data-confirm-title="Delete 203.0.113.7:8080?"`, `name="_csrf"`, "js/proxies.js", "css/proxies.css")
	mustNotContain(t, "page", body, "secret-pass", "bob:", "alice:")
	// Default order: score, best first.
	if i, j := strings.Index(body, "203.0.113.7"), strings.Index(body, "192.0.2.9"); i < 0 || j < 0 || i > j {
		t.Error("rows are not sorted by score")
	}
}

func TestProxiesFilterAndSort(t *testing.T) {
	e, _ := proxyEnv(t)
	e.login()
	_, body := e.get("/proxies?state=dead", nil)
	mustContain(t, "state=dead", body, "192.0.2.9:3128", "1 proxy")
	mustNotContain(t, "state=dead", body, "203.0.113.7:8080")

	_, body = e.get("/proxies?q=lists.test", nil)
	mustContain(t, "q", body, "198.51.100.4:1080")
	mustNotContain(t, "q", body, "203.0.113.7:8080")

	_, body = e.get("/proxies?state=inuse", nil)
	mustContain(t, "inuse", body, "203.0.113.7:8080")
	mustNotContain(t, "inuse", body, "198.51.100.4:1080")

	_, body = e.get("/proxies?sort=latency&dir=asc", nil)
	a, b, c := strings.Index(body, "203.0.113.7"), strings.Index(body, "198.51.100.4"), strings.Index(body, "192.0.2.9")
	if a >= b || b >= c { // want 120 ms, 800 ms, then unmeasured
		t.Errorf("latency order: %d %d %d", a, b, c)
	}
	mustContain(t, "sort header", body, `aria-sort="ascending"><a class="pb-th-sort" href="/proxies?dir=desc&amp;sort=latency"`)

	_, body = e.get("/proxies?q=nothing-like-this", nil)
	mustContain(t, "no match", body, "No proxies match")
}

func TestProxiesActions(t *testing.T) {
	e, fp := proxyEnv(t)
	e.login()
	back := "/proxies?state=healthy"

	res, _ := e.post("/proxies/add", url.Values{"text": {"203.0.113.8:8080\nsocks5://u:p@h:1"}, "back": {back}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != back {
		t.Fatalf("add: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	_, body := e.get(back, nil)
	mustContain(t, "add flash", body, "Added 2 proxies", "1 already in the pool")
	if len(fp.added) != 1 || !strings.Contains(fp.added[0], "socks5://u:p@h:1") {
		t.Fatalf("added %v", fp.added)
	}

	for _, tc := range []struct{ path, check string }{
		{"/proxies/p1/check", "check"}, {"/proxies/p1/disable", "disable"}, {"/proxies/p4/enable", "enable"}, {"/proxies/p3/delete", "delete"},
	} {
		if res, _ := e.post(tc.path, url.Values{"back": {"//evil.test/"}}, nil); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/proxies" {
			t.Errorf("%s: %d %s", tc.path, res.StatusCode, res.Header.Get("Location"))
		}
	}
	if !slices.EqualFunc(fp.checked, [][]string{{"p1"}}, slices.Equal) || fp.disabled["p1"] != true || fp.disabled["p4"] != false ||
		len(fp.deleted) != 1 || fp.deleted[0][0] != "p3" {
		t.Fatalf("calls: checked=%v disabled=%v deleted=%v", fp.checked, fp.disabled, fp.deleted)
	}

	e.post("/proxies/check", nil, nil)
	if n := len(fp.checked); n != 2 || len(fp.checked[1]) != 0 {
		t.Fatalf("check all: %v", fp.checked)
	}

	e.post("/proxies/nope/delete", nil, nil)
	_, body = e.get("/proxies", nil)
	mustContain(t, "gone flash", body, "already gone")

	e.post("/proxies/sources", url.Values{"url": {"socks5=https://lists.test/new.txt"}}, nil)
	e.post("/proxies/sources", url.Values{"url": {"ftp://x"}}, nil)
	_, body = e.get("/proxies", nil)
	mustContain(t, "bad source flash", body, "is not an http(s) URL")
	if len(fp.srcAdded) != 1 || fp.srcAdded[0] != "socks5=https://lists.test/new.txt" {
		t.Fatalf("sources added %v", fp.srcAdded)
	}
	// The page shows the list URL redacted; removing by what it shows still works.
	e.post("/proxies/sources/remove", url.Values{"url": {"https://…@lists.test/socks5.txt"}}, nil)
	if len(fp.srcGone) != 1 || fp.srcGone[0] != "https://alice:secret-pass@lists.test/socks5.txt" {
		t.Fatalf("sources removed %v", fp.srcGone)
	}
	e.post("/proxies/sources/remove", url.Values{"url": {"https://lists.test/http.txt"}}, nil)
	if len(fp.srcGone) != 1 {
		t.Fatal("an environment list was removed")
	}
}

func TestProxiesFormsNeedCSRF(t *testing.T) {
	e, fp := proxyEnv(t)
	e.login()
	for _, p := range []string{"/proxies/add", "/proxies/check", "/proxies/sources", "/proxies/sources/remove", "/proxies/p1/delete"} {
		res, _ := e.post(p, url.Values{"_nocsrf": {"1"}, "text": {"1.2.3.4:80"}, "url": {"https://x.test/a"}}, nil)
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s without CSRF: %d", p, res.StatusCode)
		}
	}
	if len(fp.added)+len(fp.deleted)+len(fp.checked)+len(fp.srcAdded)+len(fp.srcGone) != 0 {
		t.Fatal("a form without CSRF reached the pool")
	}
}

func TestProxiesAPI(t *testing.T) {
	e, fp := proxyEnv(t)
	res, body := e.api("GET", "/api/v1/proxies", "", nil)
	if res.StatusCode != 200 {
		t.Fatalf("list: %d %s", res.StatusCode, body)
	}
	mustNotContain(t, "list", body, "secret-pass")
	var got struct {
		Stats   web.ProxyStats  `json:"stats"`
		Proxies []web.ProxyInfo `json:"proxies"`
		Total   int             `json:"total"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Stats.Total != 5 || got.Total != 5 || got.Proxies[0].ID != "p1" || got.Proxies[2].ID != "p2" || got.Proxies[2].LatencyMS != 800 {
		t.Fatalf("list body %+v", got)
	}
	if res, body = e.api("GET", "/api/v1/proxies?state=cooling", "", nil); !strings.Contains(body, `"total":1`) {
		t.Fatalf("filtered list: %d %s", res.StatusCode, body)
	}

	res, body = e.api("POST", "/api/v1/proxies", `{"proxies":["1.2.3.4:80","socks5://h:1"],"extra":true}`, nil)
	if res.StatusCode != 200 || !strings.Contains(body, `"added":2`) || fp.added[0] != "1.2.3.4:80\nsocks5://h:1" {
		t.Fatalf("add: %d %s %v", res.StatusCode, body, fp.added)
	}
	for _, bad := range []string{`{}`, `{"text":"explode"}`, `not json`} {
		if res, body = e.api("POST", "/api/v1/proxies", bad, nil); res.StatusCode != 400 || !strings.Contains(body, `"error"`) {
			t.Errorf("add %s: %d %s", bad, res.StatusCode, body)
		}
	}

	if res, _ = e.api("DELETE", "/api/v1/proxies/p2", "", nil); res.StatusCode != 204 {
		t.Errorf("delete: %d", res.StatusCode)
	}
	if res, _ = e.api("DELETE", "/api/v1/proxies/nope", "", nil); res.StatusCode != 404 {
		t.Errorf("delete unknown: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/proxies/p2/disable", "", nil); res.StatusCode != 204 || !fp.disabled["p2"] {
		t.Errorf("disable: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/proxies/p2/explode", "", nil); res.StatusCode != 404 {
		t.Errorf("unknown action: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/proxies:check", "", nil); res.StatusCode != 202 {
		t.Errorf("check all: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/proxies:check", `{"ids":["p1","p3"]}`, nil); res.StatusCode != 202 || len(fp.checked) != 2 || len(fp.checked[1]) != 2 {
		t.Errorf("check some: %d %v", res.StatusCode, fp.checked)
	}

	res, body = e.api("GET", "/api/v1/proxies/sources", "", nil)
	if res.StatusCode != 200 || !strings.Contains(body, `"fromEnv":true`) || strings.Contains(body, "secret-pass") {
		t.Fatalf("sources: %d %s", res.StatusCode, body)
	}
	if res, _ = e.api("POST", "/api/v1/proxies/sources", `{"url":"https://lists.test/x.txt"}`, nil); res.StatusCode != 201 {
		t.Errorf("add source: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/proxies/sources", `{"url":"gopher://x"}`, nil); res.StatusCode != 400 {
		t.Errorf("bad source: %d", res.StatusCode)
	}
	if res, _ = e.api("DELETE", "/api/v1/proxies/sources?url="+url.QueryEscape("https://lists.test/http.txt"), "", nil); res.StatusCode != 400 {
		t.Errorf("remove env source: %d", res.StatusCode)
	}
	if res, _ = e.api("DELETE", "/api/v1/proxies/sources?url="+url.QueryEscape("https://lists.test/none.txt"), "", nil); res.StatusCode != 404 {
		t.Errorf("remove unknown source: %d", res.StatusCode)
	}
	if res, _ = e.api("DELETE", "/api/v1/proxies/sources?url="+url.QueryEscape("https://…@lists.test/socks5.txt"), "", nil); res.StatusCode != 204 {
		t.Errorf("remove source: %d", res.StatusCode)
	}
	if res, _ = e.api("GET", "/api/v1/proxies", "", map[string]string{"Authorization": ""}); res.StatusCode != 401 {
		t.Errorf("no token: %d", res.StatusCode)
	}
}

func TestProxiesWithoutPool(t *testing.T) {
	e := newEnv(t)
	e.login()
	res, body := e.get("/proxies", nil)
	if res.StatusCode != 200 {
		t.Fatalf("page: %d", res.StatusCode)
	}
	mustContain(t, "no pool", body, "The proxy pool is not available")
	if res, _ := e.post("/proxies/add", url.Values{"text": {"1.2.3.4:80"}}, nil); res.StatusCode != 404 {
		t.Errorf("post without pool: %d", res.StatusCode)
	}
	for _, c := range []struct{ m, p string }{{"GET", "/api/v1/proxies"}, {"GET", "/api/v1/proxies/sources"}, {"POST", "/api/v1/proxies:check"}, {"DELETE", "/api/v1/proxies/p1"}} {
		if res, body := e.api(c.m, c.p, "", nil); res.StatusCode != 404 || !strings.Contains(body, "not available") {
			t.Errorf("%s %s: %d %s", c.m, c.p, res.StatusCode, body)
		}
	}
}

func TestProxiesMarkupEscaped(t *testing.T) {
	fp := newFakeProxies()
	evil := `<script>alert(1)</script>"><img src=x onerror=alert(2)>`
	fp.list = append(fp.list, web.ProxyInfo{ID: "evil", Addr: evil, Source: evil, LastError: evil, State: web.ProxyDead})
	fp.sources = append(fp.sources, web.ProxySource{URL: "https://x.test/" + evil, LastError: evil})
	e := newEnv(t, func(d *web.Deps) { d.Proxies = fp })
	e.login()
	_, body := e.get("/proxies", nil)
	mustNotContain(t, "escaped", body, "<script>alert", "<img src=x")
}

func TestProxiesTabs(t *testing.T) {
	e, _ := proxyEnv(t)
	e.login()
	// Every section is in the page; ?tab= only chooses which is shown.
	for tab, hidden := range map[string][]string{
		"":      {`id="px-panel-add" aria-labelledby="px-tab-add" hidden`, `id="px-panel-lists" aria-labelledby="px-tab-lists" hidden`},
		"lists": {`id="px-panel-proxies" aria-labelledby="px-tab-proxies" hidden`, `id="px-panel-add" aria-labelledby="px-tab-add" hidden`},
		"add":   {`id="px-panel-proxies" aria-labelledby="px-tab-proxies" hidden`, `id="px-panel-lists" aria-labelledby="px-tab-lists" hidden`},
	} {
		_, body := e.get("/proxies?tab="+tab, nil)
		mustContain(t, "tab "+tab, body, hidden...)
		mustContain(t, "tab "+tab, body, `action="/proxies/add"`, `action="/proxies/sources"`, "203.0.113.7:8080")
	}
	_, body := e.get("/proxies?tab=lists&state=dead", nil)
	mustContain(t, "lists back", body, `name="back" value="/proxies?state=dead&amp;tab=lists"`, `href="/proxies?state=dead"`)
	mustContain(t, "tabs", body, `aria-selected="true" aria-current="page">Lists`)
	_, body = e.get("/proxies?tab=nonsense", nil)
	mustContain(t, "unknown tab is the table", body, `id="px-tab-proxies" href="/proxies" aria-selected="true"`)
}

func TestProxiesRowDetails(t *testing.T) {
	e, _ := proxyEnv(t)
	e.login()
	_, body := e.get("/proxies", nil)
	// The long error is whole in the row's details; the sources and counts moved there too.
	mustContain(t, "details", body, `<summary>Details</summary>`, "TLS handshake timeout", "Last error", "Succeeded", "Source")
	// A carried direction is kept; the natural one is left out.
	_, body = e.get("/proxies?sort=latency&dir=desc", nil)
	mustContain(t, "dir", body, `name="dir" value="desc"`, `<option value="latency" selected>`)
	_, body = e.get("/proxies?sort=latency", nil)
	mustNotContain(t, "natural dir", body, `name="dir"`)
}

func (f *fakeProxies) ReloadSource(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u != "" && !slices.ContainsFunc(f.sources, func(s web.ProxySource) bool { return s.URL == u }) {
		return fmt.Errorf("%w: no such list", core.ErrNotFound)
	}
	f.reloaded = append(f.reloaded, u)
	return nil
}

// A list cut short by the pool cap can be fetched again on demand: one list,
// or every list, from the page and from the API.
func TestProxiesReloadLists(t *testing.T) {
	e, fp := proxyEnv(t)
	e.login()
	_, body := e.get("/proxies?tab=lists", nil)
	mustContain(t, "lists tab", body, `action="/proxies/sources/reload"`, "Reload all lists", `value="https://lists.test/http.txt"`)

	res, _ := e.post("/proxies/sources/reload", url.Values{"url": {"https://lists.test/http.txt"}, "back": {"/proxies?tab=lists"}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/proxies?tab=lists" {
		t.Fatalf("reload one: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	e.post("/proxies/sources/reload", url.Values{}, nil)
	res, _ = e.post("/proxies/sources/reload", url.Values{"url": {"https://nope.test/x.txt"}}, nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("unknown list: %d", res.StatusCode)
	}
	fp.mu.Lock()
	got := slices.Clone(fp.reloaded)
	fp.mu.Unlock()
	if !slices.Equal(got, []string{"https://lists.test/http.txt", ""}) {
		t.Fatalf("reloaded %q", got)
	}
}

func TestAPIProxiesReloadLists(t *testing.T) {
	e, fp := proxyEnv(t)
	if res, body := e.api("POST", "/api/v1/proxies/sources:reload?url=https://lists.test/http.txt", "", nil); res.StatusCode != http.StatusAccepted {
		t.Fatalf("reload one: %d %s", res.StatusCode, body)
	}
	if res, _ := e.api("POST", "/api/v1/proxies/sources:reload", "", nil); res.StatusCode != http.StatusAccepted {
		t.Fatalf("reload all: %d", res.StatusCode)
	}
	if res, _ := e.api("POST", "/api/v1/proxies/sources:reload?url=https://nope.test/x", "", nil); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown list: %d", res.StatusCode)
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.reloaded) != 2 {
		t.Fatalf("reloaded %q", fp.reloaded)
	}
}
