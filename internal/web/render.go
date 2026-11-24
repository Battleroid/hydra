package web

import (
	"bytes"
	"embed"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed all:templates
var templateFS embed.FS

// Page is what a handler passes to Renderer.Page.
type Page struct {
	Title   string   // <title> prefix; empty shows only the site name
	Scripts []string // extra ES modules, e.g. "js/queue.js"
	Data    any
}

// Site is per-request data every template can use as .Site.
type Site struct {
	Name string
}

// Layouts: the app shell for signed-in pages, a centred card for sign-in and errors.
const (
	LayoutApp  = "app"
	LayoutAuth = "auth"
)

// pageLayouts pins the pages that do not use the app shell.
var pageLayouts = map[string]string{
	"auth/login": LayoutAuth,
	"core/error": LayoutAuth,
}

// navPrefixes maps URL paths to nav entries; the first entry whose path is the
// request path or a parent of it wins.
var navPrefixes = []struct{ path, key string }{
	{"/jobs", "queue"},
	{"/library", "library"},
	{"/rules", "rules"},
	{"/settings", "settings"},
}

// NavKey names the nav entry a URL belongs to: "queue", "library", "rules",
// "settings", or "" for none.
func NavKey(u *url.URL) string {
	p := u.Path
	if p == "/" {
		return "queue"
	}
	for _, e := range navPrefixes {
		if p == e.path || strings.HasPrefix(p, e.path+"/") {
			return e.key
		}
	}
	return ""
}

type view struct {
	Page
	Site   Site
	Path   string
	NavKey string
	Layout string
	CSRF   string
	Flash  *flash
	// SignOut shows the sign-out control (not in open mode).
	SignOut bool
	// Pool shows the Proxies page in the nav (the server has a pool).
	Pool bool
}

// Renderer executes page templates.
type Renderer struct {
	pages  map[string]*template.Template
	assets *Assets
	site   Site
	log    *slog.Logger
	s      *Server
}

// NewRenderer parses every template. Layout and partials live in
// templates/_layout and templates/_partials; every other
// templates/<feature>/<page>.html is a page, named "<feature>/<page>", that
// defines "content" and any fragments htmx swaps.
func NewRenderer(assets *Assets, site Site, log *slog.Logger) (*Renderer, error) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		return nil, err
	}
	rd := &Renderer{pages: map[string]*template.Template{}, assets: assets, site: site, log: log}
	base := template.New("").Funcs(rd.funcs())
	for _, dir := range []string{"_layout", "_partials"} {
		if base, err = base.ParseFS(sub, dir+"/*.html"); err != nil {
			return nil, fmt.Errorf("parse %s: %w", dir, err)
		}
	}
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") || strings.HasPrefix(p, "_") {
			return err
		}
		t, err := base.Clone()
		if err != nil {
			return err
		}
		b, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		if _, err := t.New(p).Parse(string(b)); err != nil {
			return fmt.Errorf("parse %s: %w", p, err)
		}
		rd.pages[strings.TrimSuffix(p, ".html")] = t
		return nil
	})
	return rd, err
}

// Names lists the page templates (for tests).
func (rd *Renderer) Names() []string {
	var n []string
	for k := range rd.pages {
		n = append(n, k)
	}
	slices.Sort(n)
	return n
}

// Page renders a full page.
func (rd *Renderer) Page(w http.ResponseWriter, r *http.Request, status int, name string, p Page) {
	rd.exec(w, r, status, name, "base", p)
}

// Fragment renders one named template from a page file (for htmx swaps).
func (rd *Renderer) Fragment(w http.ResponseWriter, r *http.Request, status int, name, block string, p Page) {
	rd.exec(w, r, status, name, block, p)
}

func (rd *Renderer) exec(w http.ResponseWriter, r *http.Request, status int, name, block string, p Page) {
	t, ok := rd.pages[name]
	if !ok {
		rd.log.Error("unknown template", "name", name)
		http.Error(w, "template missing", http.StatusInternalServerError)
		return
	}
	v := view{Page: p, Site: rd.site, Path: r.URL.Path, NavKey: NavKey(r.URL), Layout: LayoutApp, Pool: rd.s == nil || rd.s.d.Proxies != nil}
	if l, ok := pageLayouts[name]; ok {
		v.Layout = l
	}
	if rd.s != nil {
		v.CSRF = rd.s.auth.csrfToken(w, r)
		v.SignOut = !rd.s.auth.open && v.Layout == LayoutApp
		if block == "base" {
			v.Flash = takeFlash(w, r, rd.s.auth)
		}
	}
	var buf bytes.Buffer
	var dot any = v
	if block != "base" {
		dot = p.Data // fragments take the page data itself
	}
	if err := t.ExecuteTemplate(&buf, block, dot); err != nil {
		rd.log.Error("render", "template", name, "block", block, "err", err)
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Add("Vary", "HX-Request")
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-store")
	}
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (rd *Renderer) funcs() template.FuncMap {
	return template.FuncMap{
		"asset": func(p string) (string, error) { return rd.assets.URL(p) },
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: odd number of arguments")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
		"list":      func(v ...any) []any { return v },
		"bytes":     HumanBytes,
		"rate":      HumanRate,
		"duration":  HumanDuration,
		"datetime":  func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") },
		"clock":     func(t time.Time) string { return t.UTC().Format("15:04:05") },
		"day":       func(t time.Time) string { return t.UTC().Format("2006-01-02") },
		"iso":       func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"when":      when,
		"ext":       path.Ext,
		"lower":     strings.ToLower,
		"join":      strings.Join,
		"add":       func(a, b int) int { return a + b },
		"sub":       func(a, b int) int { return a - b },
		"hasPrefix": strings.HasPrefix,
		"attrs":     htmlAttrs,
		"mark":      brandMark,
		"truncmid":  truncMid,
		"pathesc":   pathEscape,
		"libhref":   libraryHref,
		"pathdir":   parentRel,
		"plural": func(n int, one, many string) string {
			if n == 1 {
				return one
			}
			return many
		},
		"pct": func(f float64) string { return fmt.Sprintf("%.0f", f) },
	}
}

// when is the time.Time in v (a time.Time or *time.Time), or the zero time.
func when(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case *time.Time:
		if t != nil {
			return *t
		}
	}
	return time.Time{}
}

// attrName is what the attrs func lets through: script hooks and htmx
// attributes, never event handlers, styles or URL-typed attributes but rel.
var attrName = regexp.MustCompile(`^(?:(?:data|hx|aria)-[a-z0-9-]+|rel|target)$`)

// htmlAttrs renders a dict of extra attributes as ` name="value"` pairs,
// names sorted, values escaped. html/template refuses attribute names that
// come from data, so they are checked here.
func htmlAttrs(v any) (template.HTMLAttr, error) {
	if v == nil {
		return "", nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return "", fmt.Errorf("attrs: want a dict, got %T", v)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		// hx-on* (and data-hx-on*) are htmx's inline event handlers.
		if !attrName.MatchString(k) || strings.HasPrefix(k, "hx-on") || strings.HasPrefix(k, "data-hx-on") {
			return "", fmt.Errorf("attrs: attribute %q is not allowed", k)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, ` %s="%s"`, k, html.EscapeString(fmt.Sprint(m[k])))
	}
	return template.HTMLAttr(b.String()), nil // #nosec G203 -- names allowlisted, values escaped
}

// brandMark is the two-letter mark beside the site name.
func brandMark(name string) string {
	r := []rune(strings.ToLower(strings.TrimSpace(name)))
	if len(r) > 2 {
		r = r[:2]
	}
	return string(r)
}

// truncMid shortens s to about n characters by cutting the middle.
func truncMid(s string, n int) string {
	r := []rune(s)
	if len(r) <= n || n < 8 {
		return s
	}
	head := (n - 1) * 2 / 3
	tail := n - 1 - head
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}

// pathEscape escapes each segment of a slash-separated library path so it can
// sit in a URL path: '#', '?', '%' and spaces in file names survive.
func pathEscape(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// HumanBytes formats a size with SI units ("4.1 MB").
func HumanBytes(n int64) string {
	const unit = 1000
	if n < 0 {
		n = 0
	}
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	if v >= 100 {
		return fmt.Sprintf("%.0f %cB", v, "KMGTPE"[exp])
	}
	s := fmt.Sprintf("%.1f", v)
	s = strings.TrimSuffix(s, ".0")
	return fmt.Sprintf("%s %cB", s, "KMGTPE"[exp])
}

// HumanRate formats bytes per second ("3.2 MB/s"); "—" when idle.
func HumanRate(bps float64) string {
	if bps < 1 {
		return "—"
	}
	return HumanBytes(int64(bps)) + "/s"
}

// HumanDuration formats seconds as "1:02:03" or "4:05".
func HumanDuration(sec float64) string {
	if sec <= 0 {
		return "—"
	}
	s := int64(sec + 0.5)
	h, m, ss := s/3600, s%3600/60, s%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, ss)
	}
	return fmt.Sprintf("%d:%02d", m, ss)
}
