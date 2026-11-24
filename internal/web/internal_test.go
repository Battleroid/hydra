package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Every vendored file under static/vendor is the upstream's, byte for byte:
// each has a line in VENDOR.md with its sha256, and every line names a file
// that is there.
func TestVendoredFileHashes(t *testing.T) {
	md, err := fs.ReadFile(staticFS, "static/vendor/VENDOR.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| `((?:patchbay|htmx)/[^`]+)` \\| `([0-9a-f]{64})` \\|$")
	want := map[string]string{}
	for _, m := range row.FindAllStringSubmatch(string(md), -1) {
		want[m[1]] = m[2]
	}
	if len(want) < 10 {
		t.Fatalf("VENDOR.md lists only %d vendored files", len(want))
	}
	seen := map[string]bool{}
	err = fs.WalkDir(staticFS, "static/vendor", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, "VENDOR.md") {
			return err
		}
		name := strings.TrimPrefix(p, "static/vendor/")
		seen[name] = true
		b, err := fs.ReadFile(staticFS, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		switch h, ok := want[name]; {
		case !ok:
			t.Errorf("%s is not listed in VENDOR.md", name)
		case h != hex.EncodeToString(sum[:]):
			t.Errorf("%s: sha256 %x, VENDOR.md says %s", name, sum, h)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("VENDOR.md lists %s, which is not vendored", name)
		}
	}
}

// The CSP forbids inline script and style, so no template may carry them:
// no style attribute, no event-handler attribute, no inline <script> (other
// than the data blocks of type application/json), no javascript: URL.
func TestTemplatesCarryNoInlineScriptOrStyle(t *testing.T) {
	style := regexp.MustCompile(`(?i)\sstyle\s*=`)
	handler := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	inlineScript := regexp.MustCompile(`(?is)<script\b([^>]*)>`)
	n := 0
	err := fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") {
			return err
		}
		n++
		b, err := fs.ReadFile(templateFS, p)
		if err != nil {
			return err
		}
		// Comments may describe the rules; they are not output.
		src := regexp.MustCompile(`(?s)\{\{/\*.*?\*/\}\}`).ReplaceAllString(string(b), "")
		if style.MatchString(src) {
			t.Errorf("%s: style attribute", p)
		}
		if handler.MatchString(src) {
			t.Errorf("%s: event handler attribute", p)
		}
		if strings.Contains(strings.ToLower(src), "javascript:") {
			t.Errorf("%s: javascript: URL", p)
		}
		for _, m := range inlineScript.FindAllStringSubmatch(src, -1) {
			attrs := m[1]
			if !strings.Contains(attrs, "src=") && !strings.Contains(attrs, `type="application/json"`) {
				t.Errorf("%s: inline <script%s>", p, attrs)
			}
		}
		if strings.Contains(src, "<style") {
			t.Errorf("%s: <style> element", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 8 {
		t.Fatalf("checked only %d templates", n)
	}
}

// Script files may not reach for eval or build code from strings.
func TestScriptsAvoidEval(t *testing.T) {
	bad := regexp.MustCompile(`\beval\s*\(|new\s+Function\s*\(|document\.write\s*\(|setTimeout\s*\(\s*["']`)
	err := fs.WalkDir(staticFS, "static/js", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := fs.ReadFile(staticFS, p)
		if bad.Match(b) {
			t.Errorf("%s uses eval or an equivalent", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// app.css is layout only, on kit tokens: no selector that names a kit class,
// no raw px but 1px and 2px, no hex colors.
func TestAppCSSIsLayoutOnly(t *testing.T) {
	b, err := fs.ReadFile(staticFS, "static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
	px := regexp.MustCompile(`(^|[^\w.-])(\d*\.?\d+)px\b`)
	hex := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	rule := regexp.MustCompile(`([^{}]*)\{([^{}]*)\}`)
	n := 0
	for _, m := range rule.FindAllStringSubmatch(css, -1) {
		n++
		sel, decl := strings.TrimSpace(m[1]), m[2]
		if strings.Contains(sel, ".pb-") {
			t.Errorf("app.css: selector %q names a kit class; give the element an app- class", sel)
		}
		for _, p := range px.FindAllStringSubmatch(decl, -1) {
			if p[2] != "1" && p[2] != "2" {
				t.Errorf("app.css: %q uses %spx; use a token or rem", sel, p[2])
			}
		}
		if h := hex.FindString(decl); h != "" {
			t.Errorf("app.css: %q uses the color %s; use a color token", sel, h)
		}
	}
	for _, m := range regexp.MustCompile(`@[a-z-]+[^{;]*\{`).FindAllString(css, -1) {
		if strings.Contains(m, ".pb-") {
			t.Errorf("app.css: at-rule %q names a kit class", m)
		}
	}
	if n < 20 {
		t.Fatalf("app.css: parsed only %d rules", n)
	}
}

func TestRouterRequiresAccess(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("registering a route without an access level must panic")
		}
	}()
	newRouter(nil).Handle("GET /x", nil)
}

func TestNavKey(t *testing.T) {
	for in, want := range map[string]string{
		"/": "queue", "/jobs/abc": "queue", "/library": "library", "/library/raw/x.mp4": "library",
		"/rules": "rules", "/settings": "settings", "/settings/tokens": "settings", "/elsewhere": "", "/rulesx": "",
	} {
		u, _ := url.Parse(in)
		if got := NavKey(u); got != want {
			t.Errorf("NavKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "/",
		"/rules":                 "/rules",
		"/jobs/1?x=y":            "/jobs/1?x=y",
		"//evil.example":         "/",
		"/\\evil.example":        "/",
		"https://evil.example/":  "/",
		"javascript:alert(1)":    "/",
		"/login":                 "/",
		"/logout":                "/",
		"/ok\r\nSet-Cookie: x=1": "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseQuery(t *testing.T) {
	f, notes := parseQuery(`status:failed host:Example.com "two words" plain`, false, 1)
	if len(f.Status) != 1 || f.Status[0] != core.StatusFailed || f.Host != "example.com" || f.Query != "two words plain" || len(notes) != 0 {
		t.Fatalf("got %+v %v", f, notes)
	}
	f, _ = parseQuery("status:active", true, 3)
	if len(f.Status) != 3 || !f.ShowHidden || f.Offset != 2*pageSize {
		t.Fatalf("active/hidden/page: %+v", f)
	}
	f, _ = parseQuery("-status:done,failed", false, 1)
	for _, st := range f.Status {
		if st == core.StatusDone || st == core.StatusFailed {
			t.Fatalf("excluded status kept: %v", f.Status)
		}
	}
	if len(f.Status) != 7 {
		t.Fatalf("want 7 statuses left, got %v", f.Status)
	}
	f, notes = parseQuery("status:bogus host:*.example.com -host:x", false, 1)
	if len(f.Status) != 0 || f.Host != "" || len(notes) != 3 {
		t.Fatalf("bad terms must be reported, not applied: %+v %v", f, notes)
	}
	f, _ = parseQuery("status:done -status:done", false, 1)
	if len(f.Status) != 1 || f.Status[0] != noStatus {
		t.Fatalf("contradiction must match nothing: %v", f.Status)
	}
	f, _ = parseQuery("unknown:key text", false, 1)
	if f.Query != "unknown:key text" {
		t.Fatalf("unknown keys are text: %q", f.Query)
	}
}

func TestRedactJob(t *testing.T) {
	hdr := &core.Headers{Cookie: "a=b", Authorization: "Bearer x", Referer: "https://r/"}
	j := core.Job{
		Request:  core.Request{Headers: core.Headers{Cookie: "sid=1", Authorization: "Bearer y", UserAgent: "ua"}, Media: []core.MediaHint{{URL: "https://m", Headers: hdr}}},
		Resolved: &core.Resolved{Headers: core.Headers{Cookie: "z=1"}},
	}
	out := redactJob(j)
	if out.Request.Headers.Cookie != redacted || out.Request.Headers.Authorization != redacted || out.Request.Headers.UserAgent != "ua" {
		t.Errorf("request headers: %+v", out.Request.Headers)
	}
	if out.Request.Media[0].Headers.Cookie != redacted || out.Request.Media[0].Headers.Referer != "https://r/" {
		t.Errorf("hint headers: %+v", out.Request.Media[0].Headers)
	}
	if out.Resolved.Headers.Cookie != redacted {
		t.Errorf("resolved headers: %+v", out.Resolved.Headers)
	}
	// The input is untouched: it is the queue's own copy.
	if j.Request.Headers.Cookie != "sid=1" || hdr.Cookie != "a=b" || j.Resolved.Headers.Cookie != "z=1" {
		t.Error("redactJob edited its input")
	}
}

func TestBrokerNeverBlocksAndMarksMissed(t *testing.T) {
	b := newBroker()
	sub, err := b.subscribe("1.2.3.4", DefaultStreamLimits)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for range streamQueue * 3 {
			b.publish(newFrame("job", []byte("{}")))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on a stream that is not reading")
	}
	if !sub.missed.Load() {
		t.Error("a stream that overflowed must be marked as having missed events")
	}
}

func TestBrokerLimits(t *testing.T) {
	b := newBroker()
	lim := StreamLimits{PerClient: 2, Total: 3}.withDefaults()
	var subs []*subscriber
	for i, ip := range []string{"a", "a", "b"} {
		s, err := b.subscribe(ip, lim)
		if err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
		subs = append(subs, s)
	}
	if _, err := b.subscribe("a", lim); err == nil {
		t.Error("third stream from one client must be refused")
	}
	if _, err := b.subscribe("c", lim); err == nil {
		t.Error("stream over the total cap must be refused")
	}
	b.unsubscribe(subs[0])
	if _, err := b.subscribe("a", lim); err != nil {
		t.Errorf("a freed slot must be reusable: %v", err)
	}
}

func TestAttrsRefusesHandlersAndStyle(t *testing.T) {
	if _, err := htmlAttrs(map[string]any{"onclick": "x()"}); err == nil {
		t.Error("onclick must be refused")
	}
	if _, err := htmlAttrs(map[string]any{"style": "x"}); err == nil {
		t.Error("style must be refused")
	}
	if _, err := htmlAttrs(map[string]any{"hx-on:click": "x"}); err == nil {
		t.Error("hx-on must be refused")
	}
	got, err := htmlAttrs(map[string]any{"hx-get": `/a?b="c"`, "data-x": 1})
	if err != nil || !strings.Contains(string(got), `hx-get="/a?b=&#34;c&#34;"`) {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestFormatting(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1 KB", 1500: "1.5 KB", 4_100_000: "4.1 MB", 2_000_000_000_000: "2 TB"} {
		if got := HumanBytes(in); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", in, got, want)
		}
	}
	if HumanRate(0) != "—" || HumanRate(2_500_000) != "2.5 MB/s" {
		t.Error("HumanRate")
	}
	if HumanDuration(65) != "1:05" || HumanDuration(3725) != "1:02:05" || HumanDuration(0) != "—" {
		t.Error("HumanDuration")
	}
	if got := truncMid("abcdefghijklmnopqrstuvwxyz", 10); len([]rune(got)) != 10 || !strings.Contains(got, "…") {
		t.Errorf("truncMid: %q", got)
	}
	if got := pathEscape("a b/c#d/e%f?g"); got != "a%20b/c%23d/e%25f%3Fg" {
		t.Errorf("pathEscape: %q", got)
	}
}

func TestLoginLimiter(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	l.now = func() time.Time { return now }
	for range 5 {
		if ok, _ := l.allow("ip"); !ok {
			t.Fatal("blocked too early")
		}
		l.fail("ip")
	}
	if ok, wait := l.allow("ip"); ok || wait <= 0 {
		t.Fatalf("sixth attempt must wait, got ok=%v wait=%v", ok, wait)
	}
	if ok, _ := l.allow("other"); !ok {
		t.Error("another address must be unaffected")
	}
	now = now.Add(16 * time.Minute)
	if ok, _ := l.allow("ip"); !ok {
		t.Error("the lockout must end")
	}
	l.maxIPs = 3
	for _, ip := range []string{"a", "b", "c", "d", "e"} {
		l.fail(ip)
	}
	if len(l.byIP) > 3 {
		t.Errorf("limiter table grew to %d", len(l.byIP))
	}
}
