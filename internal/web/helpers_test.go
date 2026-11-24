package web_test

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
	"github.com/Battleroid/hls-hydra/internal/web/webtest"
)

const password = "hunter2"

// env is a running server on fakes, with a cookie-keeping client that does
// not follow redirects (the tests look at them).
type env struct {
	t    *testing.T
	srv  *web.Server
	ts   *httptest.Server
	deps web.Deps
	jobs *webtest.Jobs
	lib  *webtest.Library
	c    *http.Client
}

func newEnv(t *testing.T, mods ...func(*web.Deps)) *env {
	t.Helper()
	return newEnvLimits(t, web.StreamLimits{}, mods...)
}

func newEnvLimits(t *testing.T, lim web.StreamLimits, mods ...func(*web.Deps)) *env {
	t.Helper()
	d, jobs, lib := webtest.Deps()
	d.PublicURL = "http://hydra.test"
	for _, m := range mods {
		m(&d)
	}
	srv, err := web.NewServerWithLimits(d, lim)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	jar, _ := cookiejar.New(nil)
	e := &env{t: t, srv: srv, ts: ts, deps: d, jobs: jobs, lib: lib, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})
	return e
}

func (e *env) url(p string) string { return e.ts.URL + p }

// csrf is the CSRF token the browser would hold: the cookie's token part.
func (e *env) csrf() string {
	u, _ := url.Parse(e.ts.URL)
	for _, c := range e.c.Jar.Cookies(u) {
		if c.Name == "hydra_csrf" {
			tok, _, _ := strings.Cut(c.Value, ".")
			return tok
		}
	}
	return ""
}

func (e *env) cookie(name string) string {
	u, _ := url.Parse(e.ts.URL)
	for _, c := range e.c.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

var csrfField = regexp.MustCompile(`name="_csrf" value="([^"]+)"`)

// login signs in through the real form.
func (e *env) login() {
	e.t.Helper()
	_, body := e.get("/login", nil)
	m := csrfField.FindStringSubmatch(body)
	if m == nil {
		e.t.Fatalf("no csrf field on the login page:\n%s", body)
	}
	res, _ := e.post("/login", url.Values{"password": {password}, "_csrf": {m[1]}}, nil)
	if res.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("login: %d", res.StatusCode)
	}
	if e.cookie("hydra_session") == "" {
		e.t.Fatal("login set no session cookie")
	}
}

func (e *env) do(req *http.Request) (*http.Response, string) {
	e.t.Helper()
	res, err := e.c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func (e *env) get(p string, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.url(p), nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.do(req)
}

// post sends a form with the page's CSRF token in the field, as a browser form does.
func (e *env) post(p string, form url.Values, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if form.Get("_csrf") == "" && form.Get("_nocsrf") == "" {
		form.Set("_csrf", e.csrf())
	}
	form.Del("_nocsrf")
	req, _ := http.NewRequest(http.MethodPost, e.url(p), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.do(req)
}

// api sends JSON with the bearer token (as the userscript does).
func (e *env) api(method, p, body string, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.url(p), r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer env-secret")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	// A bearer client has no cookies.
	c := &http.Client{CheckRedirect: e.c.CheckRedirect}
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// seedJob adds a job in the given state.
func (e *env) seedJob(title string, st core.Status) *core.Job {
	j := e.jobs.Add(core.Job{
		Request: core.Request{PageURL: "https://example.com/watch/" + strings.ReplaceAll(strings.ToLower(title), " ", "-"), Title: title}, Status: st,
		Host: "example.com", Title: title, Rule: "default", DestPath: "Inbox/" + title + ".mp4", CreatedAt: time.Now(),
	})
	return j
}

func mustContain(t *testing.T, what, body string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(body, n) {
			t.Errorf("%s: missing %q in:\n%s", what, n, clip(body))
		}
	}
}

func mustNotContain(t *testing.T, what, body string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(body, n) {
			t.Errorf("%s: contains %q in:\n%s", what, n, clip(body))
		}
	}
}

func clip(s string) string {
	if len(s) > 3000 {
		return s[:3000] + "…"
	}
	return s
}
