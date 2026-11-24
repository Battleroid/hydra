package router

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const captureRules = `
root: /downloads
defaults: { overwrite: rename }
rules:
  - name: videos
    match: { host: "*.example.com", path: '^/videos/(?P<slug>.+?)---(?P<id>\d+)\.html$' }
    dest: 'videos/example/{{ .slug | replace "---" " " | replace "--" " & " | replace "-" " " | title }} [{{ .id }}].{{ .ext }}'
    proxy: socks5://vpn:1080
    quality: { maxHeight: 1080 }
    overwrite: skip
  - name: titled
    match: { host: [example.org, "*.example.net"], title: '^(?P<show>[^-]+) - (?P<ep>\d+)$' }
    dest: 'shows/{{ .show | trim | slug }}/{{ .show | trim }} E{{ .ep | pad 3 }}.{{ .ext }}'
  - name: byvar
    match: { url: 'https://vars\.test/' }
    dest: '{{ .category | default "misc" }}/{{ .title }}.{{ .ext }}'
  - name: default
    dest: '{{ .host }}/{{ now | date "2006-01" }}/{{ .title | default .id | trunc 120 }}.{{ .ext }}'
`

func mustParse(t *testing.T, text string) *Rules {
	t.Helper()
	rs, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return rs
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func render(t *testing.T, rs *Rules, page, title string, vars, extra map[string]string) (string, *Match) {
	t.Helper()
	m, err := rs.Match(mustURL(t, page), title, vars)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	rel, err := m.Render(extra)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return rel, m
}

func TestPathCaptureExample(t *testing.T) {
	rs := mustParse(t, captureRules)
	rel, m := render(t, rs, "https://www.example.com/videos/jane-doe--john-roe---a-sample-video---48213.html",
		"ignored", nil, map[string]string{"ext": "mp4"})
	if want := "videos/example/Jane Doe & John Roe A Sample Video [48213].mp4"; rel != want {
		t.Fatalf("got %q\nwant %q", rel, want)
	}
	if m.Rule != "videos" || m.Proxy != "socks5://vpn:1080" || m.Quality.MaxHeight != 1080 || m.Overwrite != core.OverwriteSkip {
		t.Fatalf("match = %+v", m)
	}
	if m.Captures["id"] != "48213" {
		t.Fatalf("captures = %v", m.Captures)
	}
}

func TestPoolModes(t *testing.T) {
	rs := mustParse(t, `rules:
  - name: spread
    match: { host: a.test }
    dest: x
    pool: Spread
  - name: single
    match: { host: b.test }
    dest: x
    pool: single
  - name: own-proxy
    match: { host: c.test }
    dest: x
    proxy: socks5://vpn:1080
    pool: off
  - name: default
    dest: x
`)
	for host, want := range map[string]string{"a.test": PoolSpread, "b.test": PoolSingle, "c.test": PoolOff, "d.test": ""} {
		u, _ := url.Parse("https://" + host + "/v")
		m, err := rs.Match(u, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if m.Pool != want {
			t.Errorf("%s: pool %q, want %q", host, m.Pool, want)
		}
	}
}

func TestDirectKey(t *testing.T) {
	rs := mustParse(t, `rules:
  - name: mixed
    match: { host: a.test }
    dest: x
    pool: spread
    direct: Mix
  - name: strict
    match: { host: b.test }
    dest: x
    pool: single
    direct: never
  - name: default
    dest: x
`)
	for host, want := range map[string]string{"a.test": DirectMix, "b.test": DirectNever, "d.test": ""} {
		u, _ := url.Parse("https://" + host + "/v")
		m, err := rs.Match(u, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if m.Direct != want {
			t.Errorf("%s: direct %q, want %q", host, m.Direct, want)
		}
	}
}

func TestMatchPrecedence(t *testing.T) {
	now := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = time.Now })
	rs := mustParse(t, captureRules)

	tests := []struct {
		name, page, title string
		vars              map[string]string
		rule, path        string
	}{
		{"host glob matches bare domain? path regex fails -> default", "https://example.com/other", "T", nil, "default", "example.com/2026-03/T.mp4"},
		{"bare domain with matching path", "https://example.com/videos/a-b---12345.html", "", nil, "videos", "videos/example/A B [12345].mp4"},
		{"host list second entry + title capture", "https://example.org/x", "Some Show - 7", nil, "titled", "shows/some-show/Some Show E007.mp4"},
		{"host list glob entry", "https://a.b.example.net/x", "Show - 12", nil, "titled", "shows/show/Show E012.mp4"},
		{"title regex fails -> default", "https://example.org/x", "nope", nil, "default", "example.org/2026-03/nope.mp4"},
		{"all conditions must match", "https://other.org/x", "Some Show - 7", nil, "default", "other.org/2026-03/Some Show - 7.mp4"},
		{"url regex with client var", "https://vars.test/a", "Hello", map[string]string{"category": "Music"}, "byvar", "Music/Hello.mp4"},
		{"missing client var -> default func", "https://vars.test/a", "Hello", nil, "byvar", "misc/Hello.mp4"},
		{"id fallback in default", "https://x.com/v/998877/watch", "", nil, "default", "x.com/2026-03/998877.mp4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rel, m := render(t, rs, tc.page, tc.title, tc.vars, map[string]string{"ext": "mp4"})
			if m.Rule != tc.rule || rel != tc.path {
				t.Fatalf("rule=%q path=%q; want %q %q", m.Rule, rel, tc.rule, tc.path)
			}
		})
	}
}

func TestHostGlob(t *testing.T) {
	tests := []struct {
		pat, host string
		want      bool
	}{
		{"*.x.com", "x.com", true},
		{"*.x.com", "a.x.com", true},
		{"*.x.com", "a.b.x.com", true},
		{"*.x.com", "xx.com", false},
		{"*.x.com", "evilx.com", false},
		{"*.x.com", "x.com.evil.org", false},
		{"x.com", "www.x.com", false},
		{"x.com", "x.com", true},
		{"*", "anything.example", true},
		{"cdn*.x.com", "cdn3.x.com", true},
		{"cdn*.x.com", "x.com", false},
	}
	for _, tc := range tests {
		if got := HostGlob(tc.pat, tc.host); got != tc.want {
			t.Errorf("HostGlob(%q,%q)=%v want %v", tc.pat, tc.host, got, tc.want)
		}
	}
}

func TestHostIsCaseAndPortInsensitive(t *testing.T) {
	rs := mustParse(t, captureRules)
	m, err := rs.Match(mustURL(t, "https://WWW.Example.com:8443/videos/a---1234.html"), "", nil)
	if err != nil || m.Rule != "videos" {
		t.Fatalf("m=%v err=%v", m, err)
	}
}

func TestVarsAndMissing(t *testing.T) {
	rs := mustParse(t, `
rules:
  - name: default
    dest: 'h={{.host}} d={{.domain}} p={{.path}} id={{.id}} k={{.kind}} w={{.width}}x{{.height}} dur={{.duration}} job={{.job}} q={{.query.v}}|{{.query.none}} nothing=[{{.nothing}}] c={{.c}} rule={{.rule}}'
`)
	m, err := rs.Match(mustURL(t, "https://www.bbc.co.uk/a/b/12345-9876/c?v=abc&v=zzz"), "T", map[string]string{"c": "client"})
	if err != nil {
		t.Fatal(err)
	}
	// Bypass the sanitiser to look at the raw template output.
	_, vars, err := m.RenderVars(map[string]string{"kind": "hls", "width": "1280", "height": "720", "duration": "61.5", "job": "j1", "ext": "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"host": "www.bbc.co.uk", "domain": "bbc.co.uk", "path": "/a/b/12345-9876/c", "id": "9876",
		"kind": "hls", "width": "1280", "height": "720", "duration": "61.5", "job": "j1", "c": "client",
		"query.v": "abc", "rule": "default", "ext": "mkv", "title": "T",
	}
	for k, v := range want {
		if vars[k] != v {
			t.Errorf("vars[%q]=%q want %q", k, vars[k], v)
		}
	}
	rel, err := m.Render(map[string]string{"kind": "hls", "width": "1280", "height": "720", "duration": "61.5", "job": "j1", "ext": "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rel, "no value") || strings.Contains(rel, "<") {
		t.Fatalf("missing var leaked: %q", rel)
	}
	if !strings.Contains(rel, "nothing=[] c=client") {
		t.Fatalf("rel=%q", rel)
	}
}

func TestCaptureOverridesIDAndBuiltinsBeatClientVars(t *testing.T) {
	rs := mustParse(t, `
rules:
  - name: r
    match: { path: '/v/(?P<id>[a-z]+)$' }
    dest: '{{.host}}/{{.id}}'
  - name: default
    dest: '{{.host}}/{{.id}}'
`)
	rel, _ := render(t, rs, "https://h.com/v/abc", "", map[string]string{"host": "spoofed", "ext": "evil"}, map[string]string{"ext": "mp4"})
	if rel != "h.com/abc.mp4" {
		t.Fatalf("rel=%q", rel)
	}
	rel, _ = render(t, rs, "https://h.com/v/12345", "", map[string]string{"host": "spoofed"}, map[string]string{"ext": "mp4"})
	if rel != "h.com/12345.mp4" {
		t.Fatalf("rel=%q", rel)
	}
}

func TestTemplateFuncs(t *testing.T) {
	now := time.Date(2026, 11, 5, 13, 4, 5, 0, time.UTC)
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = time.Now })
	tests := []struct{ expr, want string }{
		{`{{ "AbC" | lower }}`, "abc"},
		{`{{ "AbC" | upper }}`, "ABC"},
		{`{{ "hello wORLD  éa" | title }}`, "Hello WORLD  Éa"},
		{`{{ "a-b-c" | replace "-" "+" }}`, "a+b+c"},
		{`{{ "a1b22c" | reReplace "[0-9]+" "#" }}`, "a#b#c"},
		{`{{ "a1b22c" | reReplace "([a-z])([0-9])" "$2$1" }}`, "1a2b2c"},
		{`{{ "héllo wörld" | trunc 7 }}`, "héllo w"},
		{`{{ "abc" | trunc 10 }}`, "abc"},
		{`{{ "abc" | trunc 0 }}`, ""},
		{`{{ "  Hello, World! -- Ünï  " | slug }}`, "hello-world-ünï"},
		{`{{ "" | default "x" }}`, "x"},
		{`{{ "y" | default "x" }}`, "y"},
		{`{{ .nothing | default .also | default "z" }}`, "z"},
		{`{{ first .nothing "" "b" "c" }}`, "b"},
		{`{{ "7" | pad 3 }}`, "007"},
		{`{{ "12345" | pad 3 }}`, "12345"},
		{`{{ .height | pad 4 }}`, ""},
		{`{{ now | date "2006-01" }}`, "2026-11"},
		{`{{ now | date "02 Jan 2006 15:04" }}`, "05 Nov 2026 13:04"},
		{`{{ "  hi  " | trim }}`, "hi"},
		{`{{ "--hi--" | trim "-" }}`, "hi"},
	}
	for _, tc := range tests {
		rs := mustParse(t, "rules:\n  - name: default\n    dest: '"+strings.ReplaceAll(tc.expr, "'", "''")+"'\n")
		m, err := rs.Match(mustURL(t, "https://a.com/"), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Render with a name override avoided: read the raw output via an
		// identity-preserving name (no sanitiser-hostile chars in want).
		got, err := rawRender(m)
		if err != nil {
			t.Fatalf("%s: %v", tc.expr, err)
		}
		if got != tc.want {
			t.Errorf("%s = %q, want %q", tc.expr, got, tc.want)
		}
	}
}

// rawRender executes the destination template without sanitising.
func rawRender(m *Match) (string, error) {
	var b strings.Builder
	data := map[string]any{"query": m.query}
	for _, f := range m.rule.fields {
		data[f] = ""
	}
	for k, v := range m.vars {
		data[k] = v
	}
	err := m.rule.tmpl.Execute(&b, data)
	return b.String(), err
}

func TestFuncErrorsSurface(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: '{{ \"x\" | reReplace \"(\" \"\" }}'\n")
	m, _ := rs.Match(mustURL(t, "https://a.com/"), "", nil)
	if _, err := m.Render(nil); err == nil || !strings.Contains(err.Error(), "reReplace") {
		t.Fatalf("err=%v", err)
	}
}

func TestExtAppending(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: 'd/{{ .title }}'\n")
	tests := []struct{ title, ext, want string }{
		{"clip", "mp4", "d/clip.mp4"},
		{"clip.mp4", "mp4", "d/clip.mp4"},
		{"clip.MP4", "mp4", "d/clip.mp4"},
		{"clip.mkv", "mp4", "d/clip.mkv.mp4"},
		{"clip.", "mp4", "d/clip.mp4"},
		{"clip", ".WebM", "d/clip.webm"},
		{"clip", "", "d/clip"},
		{"clip", "m/p4", "d/clip.mp4"},
	}
	for _, tc := range tests {
		rel, _ := render(t, rs, "https://a.com/", tc.title, nil, map[string]string{"ext": tc.ext})
		if rel != tc.want {
			t.Errorf("%q+%q: %q want %q", tc.title, tc.ext, rel, tc.want)
		}
	}
}

func TestEmptyFilenameFallsBackToJobID(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: 'd/{{ .title }}'\n")
	for _, title := range []string{"", "///", "...", " . ", "<>:|"} {
		rel, _ := render(t, rs, "https://a.com/", title, nil, map[string]string{"ext": "mp4", "job": "job-42"})
		if rel != "d/job-42.mp4" {
			t.Errorf("title %q: %q", title, rel)
		}
	}
	rel, _ := render(t, rs, "https://a.com/", "", nil, map[string]string{"ext": "mp4"})
	if rel != "d/download.mp4" {
		t.Errorf("no job: %q", rel)
	}
	// Template ending in a slash.
	rs = mustParse(t, "rules:\n  - name: default\n    dest: 'dir/'\n")
	rel, _ = render(t, rs, "https://a.com/", "", nil, map[string]string{"ext": "mp4", "job": "j"})
	if rel != "dir/j.mp4" {
		t.Errorf("trailing slash: %q", rel)
	}
}

func TestEscapeAttempts(t *testing.T) {
	rs := mustParse(t, `
rules:
  - name: cap
    match: { path: '^/x/(?P<c>.*)$' }
    dest: 'lib/{{ .c }}/{{ .title }}'
  - name: default
    dest: '{{ .title }}/{{ .v }}'
`)
	t.Run("title with dotdot is refused", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/"), "..", nil)
		if _, err := m.Render(map[string]string{"ext": "mp4"}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("var value ../../x", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/"), "ok", map[string]string{"v": "../../x"})
		if _, err := m.Render(map[string]string{"ext": "mp4"}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("backslash traversal", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/"), "ok", map[string]string{"v": `..\..\x`})
		if _, err := m.Render(map[string]string{"ext": "mp4"}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("url-encoded slash in captured path", func(t *testing.T) {
		// url.Path is decoded, so ..%2f arrives as a real "../".
		m, err := rs.Match(mustURL(t, "https://a.com/x/..%2f..%2fetc"), "t", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Render(map[string]string{"ext": "mp4"}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("capture containing slash stays inside", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/x/a/b/c"), "t", nil)
		rel, err := m.Render(map[string]string{"ext": "mp4"})
		if err != nil || rel != "lib/a/b/c/t.mp4" {
			t.Fatalf("rel=%q err=%v", rel, err)
		}
	})
	t.Run("absolute path becomes relative", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/"), "ok", map[string]string{"v": "/etc/passwd"})
		rel, err := m.Render(map[string]string{"ext": "mp4"})
		if err != nil || rel != "ok/etc/passwd.mp4" {
			t.Fatalf("rel=%q err=%v", rel, err)
		}
	})
	t.Run("hidden work dir names cannot be produced", func(t *testing.T) {
		m, _ := rs.Match(mustURL(t, "https://a.com/"), ".hydra-work", map[string]string{"v": ".hydra-x"})
		rel, err := m.Render(map[string]string{"ext": "mp4"})
		if err != nil || strings.Contains(rel, ".hydra") && strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
			t.Fatalf("rel=%q err=%v", rel, err)
		}
	})
}

func TestOverrides(t *testing.T) {
	rs := mustParse(t, captureRules)
	m, err := rs.Match(mustURL(t, "https://a.com/v"), "Title", nil)
	if err != nil {
		t.Fatal(err)
	}
	extra := map[string]string{"ext": "mp4", "job": "j9"}
	tests := []struct {
		name, dest, file, want string
		wantErr                bool
	}{
		{"none", "", "", "a.com/2026-03/Title.mp4", false},
		{"dest only", "Movies/2026", "", "Movies/2026/Title.mp4", false},
		{"filename only", "", "My Clip", "a.com/2026-03/My Clip.mp4", false},
		{"both", "Movies", "My Clip", "Movies/My Clip.mp4", false},
		{"filename with ext", "", "My Clip.mp4", "a.com/2026-03/My Clip.mp4", false},
		{"dest sanitised", "A:B/C*D", "x", "AB/CD/x.mp4", false},
		{"absolute dest made relative", "/etc", "x", "etc/x.mp4", false},
		{"dest dotdot", "../out", "x", "", true},
		{"dest nested dotdot", "a/../../out", "x", "", true},
		{"filename slash dotdot", "", "../../evil", "", true},
		{"filename with dir part", "", "a/evil", "a.com/2026-03/evil.mp4", false},
		{"filename dotdot", "d", "..", "", true},
		{"filename empty-ish falls back to job", "d", "...", "d/j9.mp4", false},
	}
	nowFunc = func() time.Time { return time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { nowFunc = time.Now })
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := m.WithOverrides(tc.dest, tc.file).Render(extra)
			if tc.wantErr {
				if !errors.Is(err, ErrUnsafePath) {
					t.Fatalf("got %q err=%v, want ErrUnsafePath", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q err=%v; want %q", got, err, tc.want)
			}
		})
	}
	// WithOverrides must not mutate the original.
	if got, _ := m.Render(extra); got != "a.com/2026-03/Title.mp4" {
		t.Fatalf("original mutated: %q", got)
	}
}

func TestOverridesBypassBrokenTemplate(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: '{{ \"x\" | reReplace \"(\" \"\" }}'\n")
	m, _ := rs.Match(mustURL(t, "https://a.com/"), "", nil)
	rel, err := m.WithOverrides("d", "f").Render(map[string]string{"ext": "mp4"})
	if err != nil || rel != "d/f.mp4" {
		t.Fatalf("rel=%q err=%v", rel, err)
	}
}

func TestQueryMapAccess(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: 'q/{{ .query.v }}-{{ .query.missing }}'\n")
	rel, _ := render(t, rs, "https://a.com/w?v=abc123", "", nil, map[string]string{"ext": "mp4"})
	if rel != "q/abc123-.mp4" {
		// "abc123-" then ext: trailing "-" is legal.
		t.Fatalf("rel=%q", rel)
	}
}

func TestLongSegmentKeepsExtension(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: 'd/{{ .title }}'\n")
	title := strings.Repeat("é", 300) // 600 bytes
	rel, _ := render(t, rs, "https://a.com/", title, nil, map[string]string{"ext": "mp4"})
	file := rel[strings.LastIndex(rel, "/")+1:]
	if len(file) > MaxSegmentBytes || !strings.HasSuffix(file, ".mp4") || !strings.HasPrefix(file, "é") {
		t.Fatalf("len=%d %q", len(file), file)
	}
	if strings.ContainsRune(file, '�') {
		t.Fatal("split a rune")
	}
}

func TestRootEnvOverride(t *testing.T) {
	t.Setenv("HYDRA_LIBRARY", "/mnt/media")
	rs := mustParse(t, captureRules)
	if rs.Root != "/mnt/media" {
		t.Fatalf("root=%q", rs.Root)
	}
	t.Setenv("HYDRA_LIBRARY", "")
	if rs = mustParse(t, captureRules); rs.Root != "/downloads" {
		t.Fatalf("root=%q", rs.Root)
	}
	if rs = mustParse(t, "rules:\n  - name: default\n    dest: x\n"); rs.Root != DefaultRoot {
		t.Fatalf("root=%q", rs.Root)
	}
}

func TestOverwriteDefaults(t *testing.T) {
	rs := mustParse(t, "defaults: {overwrite: skip}\nrules:\n  - name: a\n    match: {host: a.com}\n    dest: x\n    overwrite: overwrite\n  - name: default\n    dest: x\n")
	m1, _ := rs.Match(mustURL(t, "https://a.com/"), "", nil)
	m2, _ := rs.Match(mustURL(t, "https://b.com/"), "", nil)
	if m1.Overwrite != "overwrite" || m2.Overwrite != "skip" {
		t.Fatalf("%q %q", m1.Overwrite, m2.Overwrite)
	}
	rs = mustParse(t, "rules:\n  - name: default\n    dest: x\n")
	if m, _ := rs.Match(mustURL(t, "https://b.com/"), "", nil); m.Overwrite != "rename" {
		t.Fatalf("%q", m.Overwrite)
	}
}

func TestMatchNilURL(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: x\n")
	if _, err := rs.Match(nil, "", nil); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err=%v", err)
	}
}

func TestValidation(t *testing.T) {
	tests := []struct {
		name, text string
		contains   []string
	}{
		{"empty", "", []string{"no rules"}},
		{"bad yaml", "rules: [", []string{"line"}},
		{"unknown top key", "bogus: 1\nrules:\n  - name: default\n    dest: x\n", []string{"bogus"}},
		{"unknown rule key", "rules:\n  - name: default\n    desst: x\n", []string{"desst", "line 3"}},
		{"unknown match key", "rules:\n  - name: a\n    match: {hots: a}\n    dest: x\n  - name: default\n    dest: x\n", []string{"hots"}},
		{"missing name", "rules:\n  - dest: x\n", []string{"rule #1", "name is required"}},
		{"duplicate name", "rules:\n  - name: a\n    match: {host: a}\n    dest: x\n  - name: a\n    dest: x\n", []string{"rule #2", "duplicate"}},
		{"missing dest", "rules:\n  - name: default\n", []string{`"default"`, "dest is required"}},
		{"bad path regex", "rules:\n  - name: a\n    match: {path: '('}\n    dest: x\n  - name: default\n    dest: x\n", []string{`"a"`, "match.path", "line 2"}},
		{"bad title regex", "rules:\n  - name: default\n    match: {title: '['}\n    dest: x\n", []string{"match.title"}},
		{"bad glob", "rules:\n  - name: a\n    match: {host: '[a'}\n    dest: x\n  - name: default\n    dest: x\n", []string{"match.host"}},
		{"bad template", "rules:\n  - name: default\n    dest: '{{ .x | nofunc }}'\n", []string{"dest", "nofunc"}},
		{"unclosed template", "rules:\n  - name: default\n    dest: '{{ .x '\n", []string{"dest"}},
		{"bad overwrite", "rules:\n  - name: default\n    dest: x\n    overwrite: clobber\n", []string{"overwrite", "clobber"}},
		{"bad default overwrite", "defaults: {overwrite: clobber}\nrules:\n  - name: default\n    dest: x\n", []string{"defaults.overwrite"}},
		{"bad proxy", "rules:\n  - name: default\n    dest: x\n    proxy: 'nonsense'\n", []string{"proxy"}},
		{"bad proxy scheme", "rules:\n  - name: default\n    dest: x\n    proxy: 'ftp://h:1'\n", []string{"scheme"}},
		{"negative height", "rules:\n  - name: default\n    dest: x\n    quality: {maxHeight: -1}\n", []string{"maxHeight"}},
		{"unknown pool mode", "rules:\n  - name: default\n    dest: x\n    pool: everywhere\n", []string{`"default"`, "line 2", "pool", "everywhere", "off, single or spread"}},
		{"unknown direct mode", "rules:\n  - name: default\n    dest: x\n    pool: spread\n    direct: sometimes\n", []string{`"default"`, "direct", "sometimes", "never, fallback or mix"}},
		{"pool with proxy", "rules:\n  - name: a\n    match: {host: a}\n    dest: x\n    proxy: socks5://vpn:1080\n    pool: spread\n  - name: default\n    dest: x\n", []string{"rule #1", `"a"`, "line 2", "proxy and pool"}},
		{"single pool with proxy", "rules:\n  - name: default\n    dest: x\n    pool: single\n    proxy: http://h:3128\n", []string{"proxy and pool"}},
		{"default not last", "rules:\n  - name: default\n    dest: x\n  - name: a\n    match: {host: a}\n    dest: x\n", []string{"rule #1", "must be last"}},
		{"no default", "rules:\n  - name: a\n    match: {host: a}\n    dest: x\n", []string{"last rule must have no match"}},
		{"host wrong type", "rules:\n  - name: a\n    match: {host: {x: 1}}\n    dest: x\n  - name: default\n    dest: x\n", []string{"string or a list"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.text))
			if err == nil {
				t.Fatal("want error")
			}
			for _, s := range tc.contains {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q lacks %q", err, s)
				}
			}
		})
	}
}

func TestErrorCarriesLocation(t *testing.T) {
	_, err := Parse([]byte("rules:\n  - name: a\n    match: {host: a}\n    dest: x\n  - name: b\n    match: {path: '('}\n    dest: x\n  - name: default\n    dest: x\n"))
	var re *Error
	if !errors.As(err, &re) || re.Index != 2 || re.Rule != "b" || re.Line != 5 {
		t.Fatalf("err=%#v", err)
	}
}

func TestPreviewErrors(t *testing.T) {
	rs := mustParse(t, "rules:\n  - name: default\n    dest: '{{ .title }}'\n")
	if p := Preview(rs, "not a url", "", nil); p.Error == "" {
		t.Fatal("want error for relative URL")
	}
	if p := Preview(rs, "https://a.com/", "..", nil); p.Error == "" || p.Path != "" {
		t.Fatalf("%+v", p)
	}
	p := Preview(rs, "https://a.com/", "ok", map[string]string{"ext": "webm"})
	if p.Error != "" || p.Path != "ok.webm" || p.Rule != "default" {
		t.Fatalf("%+v", p)
	}
	if p = Preview(rs, "https://a.com/", "ok", nil); p.Path != "ok.mp4" {
		t.Fatalf("default ext: %+v", p)
	}
}

func TestMissingVarsViaDollar(t *testing.T) {
	for _, dest := range []string{`a{{ $.nope }}b`, `a{{ with .title }}{{ $.nope }}{{ end }}b`, `a{{ .nope }}b`} {
		rs := mustParse(t, "rules:\n  - name: default\n    dest: '"+dest+"'\n")
		rel, _ := render(t, rs, "https://a.com/", "t", nil, map[string]string{"ext": "mp4"})
		if rel != "ab.mp4" {
			t.Errorf("%s -> %q", dest, rel)
		}
	}
}

func TestErrorsWrapInvalid(t *testing.T) {
	_, err := Parse([]byte("rules: ["))
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err=%v", err)
	}
}
