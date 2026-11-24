package web_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/web"
	"github.com/Battleroid/hls-hydra/internal/web/webtest"
)

func TestNewRejectsBadDeps(t *testing.T) {
	d, _, _ := webtest.Deps()
	short := d
	short.SessionKey = []byte("too short")
	if _, err := web.New(short); err == nil {
		t.Error("a short session key must be refused")
	}
	missing := d
	missing.Jobs = nil
	if _, err := web.New(missing); err == nil {
		t.Error("a missing service must be refused")
	}
	for _, bad := range []string{"ftp://x", "hydra.example.com", `https://x"; alert(1)//`, "https://a b.example"} {
		d2 := d
		d2.PublicURL = bad
		if _, err := web.New(d2); err == nil {
			t.Errorf("PublicURL %q must be refused: it is baked into the userscript", bad)
		}
	}
	h, err := web.New(d)
	if err != nil {
		t.Fatal(err)
	}
	h.(interface{ Shutdown() }).Shutdown()
}

func TestEveryRouteDeclaresAccess(t *testing.T) {
	e := newEnv(t)
	routes := e.srv.Routes()
	if len(routes) < 30 {
		t.Fatalf("only %d routes", len(routes))
	}
	public := map[string]bool{}
	for _, r := range routes {
		if r.Access == 0 {
			t.Errorf("%s has no access level", r.Pattern)
		}
		if r.Access == web.AccessPublic {
			public[r.Pattern] = true
		}
	}
	// The public surface is small and named; anything new here is a decision.
	want := []string{"GET /healthz", "GET /static/", "GET /userscript/hydra.user.js", "GET /login", "POST /login", "POST /logout", "GET /"}
	if len(public) != len(want) {
		t.Errorf("public routes: %v", public)
	}
	for _, w := range want {
		if !public[w] {
			t.Errorf("%s should be public", w)
		}
	}
}

func TestUIRequiresSession(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/", "/jobs/x", "/library", "/rules", "/settings", "/events", "/fragments/stats", "/jobs/x/row", "/library/raw/a.mp4"} {
		res, _ := e.get(p, nil)
		if p == "/library/raw/a.mp4" {
			// An API-capable route: no session and no token is a 401 for the client, not a redirect.
			if res.StatusCode != http.StatusSeeOther && res.StatusCode != http.StatusUnauthorized {
				t.Errorf("GET %s: %d", p, res.StatusCode)
			}
			continue
		}
		if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/login?next=") {
			t.Errorf("GET %s signed out: %d -> %q", p, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// htmx is told to go to the login page rather than swap it in.
	res, _ := e.get("/fragments/stats", map[string]string{"HX-Request": "true"})
	if res.StatusCode != http.StatusUnauthorized || res.Header.Get("HX-Redirect") == "" {
		t.Errorf("htmx signed out: %d %q", res.StatusCode, res.Header.Get("HX-Redirect"))
	}
	// A state change without a session never reaches the handler.
	res, _ = e.post("/jobs", url.Values{"urls": {"https://example.com/x"}}, nil)
	if res.StatusCode == http.StatusSeeOther && res.Header.Get("Location") == "/" {
		t.Error("a signed-out POST /jobs was accepted")
	}
	if n, _, _ := e.deps.Jobs.List(ctxBG, web.JobFilter{}); n != nil {
		t.Errorf("a job was created without a session: %v", n)
	}
}

func TestLoginFlow(t *testing.T) {
	e := newEnv(t)
	_, page := e.get("/login?next=/rules", nil)
	mustContain(t, "login page", page, `name="password"`, `name="next" value="/rules"`, `name="_csrf"`)

	// Wrong password: 401, no session.
	res, body := e.post("/login", url.Values{"password": {"nope"}}, nil)
	if res.StatusCode != http.StatusUnauthorized || e.cookie("hydra_session") != "" {
		t.Fatalf("bad password: %d session=%q", res.StatusCode, e.cookie("hydra_session"))
	}
	mustContain(t, "bad password", body, "not right")
	mustNotContain(t, "bad password", body, "hunter2")
	// An empty password never matches.
	res, _ = e.post("/login", url.Values{"password": {""}}, nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("empty password: %d", res.StatusCode)
	}

	// Right password, with a hostile next: lands on / and a session exists.
	res, _ = e.post("/login", url.Values{"password": {password}, "next": {"//evil.example"}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("login with open-redirect next: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	var sess *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "hydra_session" {
			sess = c
		}
	}
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteLaxMode || sess.Secure {
		t.Fatalf("session cookie: %+v (http PublicURL: not Secure)", sess)
	}
	if res, _ = e.get("/", nil); res.StatusCode != http.StatusOK {
		t.Errorf("GET / signed in: %d", res.StatusCode)
	}
	// Logged in, the login page sends you on.
	if res, _ = e.get("/login", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("GET /login signed in: %d", res.StatusCode)
	}
	// Logout is a POST with the token, and ends the session.
	if res, _ = e.get("/logout", nil); res.StatusCode == http.StatusSeeOther && res.Header.Get("Location") == "/login" {
		t.Error("GET /logout must not log out")
	}
	if res, _ = e.post("/logout", nil, nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	if res, _ = e.get("/", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("after logout GET / = %d", res.StatusCode)
	}
}

func TestSecureCookiesOnHTTPS(t *testing.T) {
	d, _, _ := webtest.Deps() // PublicURL is https
	h, err := web.New(d)
	if err != nil {
		t.Fatal(err)
	}
	defer h.(interface{ Shutdown() }).Shutdown()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	var csrf *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "hydra_csrf" {
			csrf = c
		}
	}
	if csrf == nil || !csrf.Secure || !csrf.HttpOnly {
		t.Fatalf("csrf cookie: %+v", csrf)
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("no HSTS on an https deployment")
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t)
	e.get("/login", nil)
	for i := range 5 {
		res, _ := e.post("/login", url.Values{"password": {"wrong" + strconv.Itoa(i)}}, nil)
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, res.StatusCode)
		}
	}
	// Locked out: even the right password is refused, and the client is told when to come back.
	res, body := e.post("/login", url.Values{"password": {password}}, nil)
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Fatalf("after 5 failures: %d retry-after=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	mustContain(t, "locked", body, "Too many wrong passwords")
	if e.cookie("hydra_session") != "" {
		t.Error("a locked-out login created a session")
	}
}

func TestCSRFRequired(t *testing.T) {
	e := newEnv(t)
	e.login()
	form := func() url.Values { return url.Values{"urls": {"https://example.com/a"}, "_nocsrf": {"1"}} }
	for name, tc := range map[string]struct {
		hdr  map[string]string
		form url.Values
	}{
		"no token":          {nil, form()},
		"wrong token":       {nil, func() url.Values { v := form(); v.Set("_csrf", "deadbeef"); return v }()},
		"cross-site origin": {map[string]string{"Origin": "https://evil.example"}, func() url.Values { v := form(); v.Del("_nocsrf"); return v }()},
		"fetch metadata":    {map[string]string{"Sec-Fetch-Site": "cross-site"}, func() url.Values { v := form(); v.Del("_nocsrf"); return v }()},
	} {
		res, _ := e.post("/jobs", tc.form, tc.hdr)
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, res.StatusCode)
		}
	}
	if list, _, _ := e.jobs.List(ctxBG, web.JobFilter{}); len(list) != 0 {
		t.Fatalf("a refused request created %d jobs", len(list))
	}
	// The header works for htmx and fetch; the field works for forms.
	req, _ := http.NewRequest("POST", e.url("/jobs"), strings.NewReader("urls=https%3A%2F%2Fexample.com%2Fa"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-CSRF-Token", e.csrf())
	if res, _ := e.do(req); res.StatusCode != http.StatusSeeOther {
		t.Errorf("header token: %d", res.StatusCode)
	}
	if res, _ := e.post("/jobs", url.Values{"urls": {"https://example.com/b"}}, nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("field token: %d", res.StatusCode)
	}
	// A token from another deployment (different key) is not accepted.
	other := newEnv(t, func(d *web.Deps) { d.SessionKey = []byte(strings.Repeat("z", 32)) })
	other.get("/login", nil)
	otherTok := other.csrf()
	if res, _ := e.post("/jobs", url.Values{"urls": {"https://example.com/c"}, "_csrf": {otherTok}}, nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("foreign token: %d", res.StatusCode)
	}
}

func TestSessionDiesWhenPasswordChanges(t *testing.T) {
	e := newEnv(t)
	e.login()
	sess := e.cookie("hydra_session")
	e2 := newEnv(t, func(d *web.Deps) { d.AdminPassword = "a different password" })
	req, _ := http.NewRequest("GET", e2.url("/"), nil)
	req.AddCookie(&http.Cookie{Name: "hydra_session", Value: sess})
	if res, _ := e2.do(req); res.StatusCode != http.StatusSeeOther {
		t.Errorf("an old session on a server with another password: %d", res.StatusCode)
	}
	forged := strings.Replace(sess, ".", ".9", 1)
	req, _ = http.NewRequest("GET", e.url("/"), nil)
	req.AddCookie(&http.Cookie{Name: "hydra_session", Value: forged})
	req2 := req.Clone(req.Context())
	c := &http.Client{CheckRedirect: e.c.CheckRedirect}
	res, err := c.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Errorf("a forged session cookie: %d", res.StatusCode)
	}
}

func TestOpenModeWithoutPassword(t *testing.T) {
	e := newEnv(t, func(d *web.Deps) { d.AdminPassword = "" })
	res, body := e.get("/", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("open UI: %d", res.StatusCode)
	}
	mustNotContain(t, "open mode", body, "Sign out")
	// Still no cross-site writes: the CSRF token is needed.
	if res, _ := e.post("/jobs", url.Values{"urls": {"https://example.com/a"}, "_csrf": {"nope"}}, nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("open mode POST without token: %d", res.StatusCode)
	}
	if res, _ := e.post("/jobs", url.Values{"urls": {"https://example.com/a"}}, nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("open mode POST with token: %d", res.StatusCode)
	}
	// Nobody can sign in to an open UI: the empty password does not match anything.
	if res, _ := e.post("/login", url.Values{"password": {""}}, nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("login on an open UI: %d", res.StatusCode)
	}
}
