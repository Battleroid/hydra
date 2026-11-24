package webtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// ---- Rules ----

// DefaultRules is the sample rule file the fake starts with.
const DefaultRules = `# Where finished downloads are filed. The first rule that matches wins.
rules:
  - name: example-clips
    host: "*.example.com"
    dest: "Clips/{host}/{title}.{ext}"
  - name: tall-videos
    host: "video.example.org"
    dest: "Video/{height}p/{title}.{ext}"
  - name: default
    dest: "Inbox/{title}.{ext}"
`

// Rules is a toy rule engine: a YAML-ish list of `- name:`, `host:` (glob)
// and `dest:` (a template over {host}, {title}, {ext}, {height}). It is only
// as smart as the tests and the demo need.
type Rules struct {
	mu   sync.Mutex
	text string
}

// NewRules returns the fake with DefaultRules.
func NewRules() *Rules { return &Rules{text: DefaultRules} }

type rule struct{ name, host, dest string }

var placeholder = regexp.MustCompile(`\{([a-z_]+)\}`)

func parseRules(text string) ([]rule, error) {
	var out []rule
	for i, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "\t") {
			return nil, fmt.Errorf("%w: line %d: tabs are not allowed in YAML, use spaces", core.ErrInvalid, i+1)
		}
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "- name:"):
			out = append(out, rule{name: strings.TrimSpace(strings.TrimPrefix(t, "- name:"))})
		case strings.HasPrefix(t, "host:") && len(out) > 0:
			out[len(out)-1].host = strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, "host:")), `"`)
		case strings.HasPrefix(t, "dest:") && len(out) > 0:
			out[len(out)-1].dest = strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, "dest:")), `"`)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: line 1: no rules found; expected a list of `- name:` entries", core.ErrInvalid)
	}
	for _, r := range out {
		if r.dest == "" {
			return nil, fmt.Errorf("%w: rule %q has no dest", core.ErrInvalid, r.name)
		}
	}
	return out, nil
}

func (r *Rules) Text() (string, error) { r.mu.Lock(); defer r.mu.Unlock(); return r.text, nil }

func (r *Rules) Save(text string) error {
	if _, err := parseRules(text); err != nil {
		return err
	}
	r.mu.Lock()
	r.text = text
	r.mu.Unlock()
	return nil
}

func glob(pattern, s string) bool {
	if pattern == "" {
		return true
	}
	re := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	ok, _ := regexp.MatchString(re, s)
	return ok
}

func (r *Rules) Test(text, pageURL, title string, vars map[string]string) web.RulePreview {
	if text == "" {
		text, _ = r.Text()
	}
	rules, err := parseRules(text)
	if err != nil {
		return web.RulePreview{Error: err.Error()}
	}
	u, err := url.Parse(pageURL)
	if err != nil || u.Host == "" {
		return web.RulePreview{Error: "not a URL"}
	}
	host := strings.ToLower(u.Hostname())
	vals := map[string]string{"host": host, "title": strings.ReplaceAll(title, "/", "-"), "ext": "mp4", "height": "720"}
	for k, v := range vars {
		vals[k] = v
	}
	if vals["title"] == "" {
		vals["title"] = "untitled"
	}
	for _, ru := range rules {
		if !glob(ru.host, host) {
			continue
		}
		var bad string
		p := placeholder.ReplaceAllStringFunc(ru.dest, func(m string) string {
			k := m[1 : len(m)-1]
			v, ok := vals[k]
			if !ok && bad == "" {
				bad = k
			}
			return v
		})
		if bad != "" {
			return web.RulePreview{Rule: ru.name, Error: fmt.Sprintf("rule %q: unknown variable {%s}", ru.name, bad)}
		}
		return web.RulePreview{Rule: ru.name, Captures: map[string]string{"host": host}, Vars: vals, Path: p}
	}
	return web.RulePreview{}
}

// ---- Library ----

type file struct {
	data []byte
	mod  time.Time
}

// Library is an in-memory tree. Paths are slash separated and relative.
// "..", absolute paths and empty segments are ErrInvalid, as the real one's
// sandbox does.
type Library struct {
	mu    sync.Mutex
	files map[string]*file
	dirs  map[string]time.Time
	// Free is what Usage reports as free space; ExtraUsed is added to the used bytes
	// (the rest of the volume).
	Free, ExtraUsed int64
}

// NewLibrary returns an empty library with 100 GB free.
func NewLibrary() *Library {
	return &Library{files: map[string]*file{}, dirs: map[string]time.Time{"": time.Now()}, Free: 100_000_000_000}
}

// Put adds a file (and its parent directories).
func (l *Library) Put(rel string, data []byte, mod time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.files[rel] = &file{data: data, mod: mod}
	for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
		l.dirs[d] = mod
	}
}

func clean(rel string) (string, error) {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return "", nil
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\x00") {
			return "", fmt.Errorf("%w: path %q leaves the library", core.ErrInvalid, rel)
		}
	}
	return rel, nil
}

func (l *Library) List(rel string) ([]web.Entry, error) {
	rel, err := clean(rel)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.dirs[rel]; !ok {
		return nil, fmt.Errorf("%q: %w", rel, core.ErrNotFound)
	}
	seen := map[string]web.Entry{}
	prefix := rel
	if prefix != "" {
		prefix += "/"
	}
	for p, f := range l.files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		name, _, nested := strings.Cut(rest, "/")
		if nested {
			seen[name] = web.Entry{Name: name, Path: prefix + name, Dir: true, ModTime: l.dirs[prefix+name]}
			continue
		}
		seen[name] = web.Entry{Name: name, Path: p, Size: int64(len(f.data)), ModTime: f.mod}
	}
	out := make([]web.Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b web.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (l *Library) Stat(rel string) (web.Entry, error) {
	rel, err := clean(rel)
	if err != nil {
		return web.Entry{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.files[rel]; ok {
		return web.Entry{Name: path.Base(rel), Path: rel, Size: int64(len(f.data)), ModTime: f.mod}, nil
	}
	if m, ok := l.dirs[rel]; ok {
		return web.Entry{Name: path.Base(rel), Path: rel, Dir: true, ModTime: m}, nil
	}
	return web.Entry{}, fmt.Errorf("%q: %w", rel, core.ErrNotFound)
}

type reader struct{ *bytes.Reader }

func (reader) Close() error { return nil }

func (l *Library) Open(rel string) (io.ReadSeekCloser, web.Entry, error) {
	e, err := l.Stat(rel)
	if err != nil {
		return nil, e, err
	}
	if e.Dir {
		return reader{bytes.NewReader(nil)}, e, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return reader{bytes.NewReader(l.files[e.Path].data)}, e, nil
}

func (l *Library) Move(from, to string) error {
	from, err := clean(from)
	if err != nil {
		return err
	}
	to, err = clean(to)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if from == "" || to == "" {
		return fmt.Errorf("%w: cannot move the library root", core.ErrInvalid)
	}
	_, isDir := l.dirs[from]
	f, isFile := l.files[from]
	if !isFile && !isDir {
		return fmt.Errorf("%q: %w", from, core.ErrNotFound)
	}
	_, fileThere := l.files[to]
	if _, dirThere := l.dirs[to]; fileThere || dirThere {
		return fmt.Errorf("%w: %s already exists", core.ErrInvalid, to)
	}
	if isDir && strings.HasPrefix(to, from+"/") {
		return fmt.Errorf("%w: cannot move %q into itself", core.ErrInvalid, from)
	}
	now := time.Now()
	if isFile {
		delete(l.files, from)
		l.files[to] = f
	} else {
		for p, f := range l.files {
			if strings.HasPrefix(p, from+"/") {
				delete(l.files, p)
				l.files[to+strings.TrimPrefix(p, from)] = f
			}
		}
		for d, m := range l.dirs {
			if d == from || strings.HasPrefix(d, from+"/") {
				delete(l.dirs, d)
				l.dirs[to+strings.TrimPrefix(d, from)] = m
			}
		}
	}
	for d := path.Dir(to); d != "." && d != "/"; d = path.Dir(d) {
		l.dirs[d] = now
	}
	return nil
}

// Remove deletes a file or an empty folder, like the real one.
func (l *Library) Remove(rel string) error {
	rel, err := clean(rel)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.files[rel]; ok {
		delete(l.files, rel)
		return nil
	}
	if _, ok := l.dirs[rel]; ok && rel != "" {
		if l.hasChildren(rel) {
			return fmt.Errorf("%w: directory not empty: %s", core.ErrInvalid, rel)
		}
		delete(l.dirs, rel)
		return nil
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot remove the library root", core.ErrInvalid)
	}
	return fmt.Errorf("%q: %w", rel, core.ErrNotFound)
}

func (l *Library) hasChildren(rel string) bool {
	for p := range l.files {
		if strings.HasPrefix(p, rel+"/") {
			return true
		}
	}
	for d := range l.dirs {
		if strings.HasPrefix(d, rel+"/") {
			return true
		}
	}
	return false
}

// RemoveAll deletes a folder and everything in it. A path with a ".hydra-"
// segment stands for a download in progress and is refused, as the real one does.
func (l *Library) RemoveAll(rel string) error {
	rel, err := clean(rel)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot remove the library root", core.ErrInvalid)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.files[rel]; ok {
		delete(l.files, rel)
		return nil
	}
	if _, ok := l.dirs[rel]; !ok {
		return fmt.Errorf("%q: %w", rel, core.ErrNotFound)
	}
	if l.tally(rel).Busy {
		return fmt.Errorf("%w: a download is still writing in that folder; cancel it or wait for it to finish (%s)", core.ErrInvalid, rel)
	}
	for p := range l.files {
		if strings.HasPrefix(p, rel+"/") {
			delete(l.files, p)
		}
	}
	for d := range l.dirs {
		if d == rel || strings.HasPrefix(d, rel+"/") {
			delete(l.dirs, d)
		}
	}
	return nil
}

// Tally counts what RemoveAll would delete.
func (l *Library) Tally(rel string) (web.Tally, error) {
	rel, err := clean(rel)
	if err != nil {
		return web.Tally{}, err
	}
	if rel == "" {
		return web.Tally{}, fmt.Errorf("%w: cannot remove the library root", core.ErrInvalid)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.files[rel]; ok {
		return web.Tally{Files: 1, Bytes: int64(len(f.data))}, nil
	}
	if _, ok := l.dirs[rel]; !ok {
		return web.Tally{}, fmt.Errorf("%q: %w", rel, core.ErrNotFound)
	}
	return l.tally(rel), nil
}

func (l *Library) tally(rel string) (t web.Tally) {
	for p, f := range l.files {
		if strings.HasPrefix(p, rel+"/") {
			t.Files++
			t.Bytes += int64(len(f.data))
			if strings.Contains(p, "/.hydra-") {
				t.Busy = true
			}
		}
	}
	for d := range l.dirs {
		if strings.HasPrefix(d, rel+"/") {
			t.Dirs++
		}
	}
	return t
}

func (l *Library) Usage() (used, free int64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.files {
		used += int64(len(f.data))
	}
	return used + l.ExtraUsed, l.Free, nil
}

// ---- Tokens ----

// Tokens keeps API tokens in memory.
type Tokens struct {
	mu   sync.Mutex
	list []tokenRow
	seq  int
}

type tokenRow struct {
	web.Token
	plain string
}

// NewTokens returns a store holding one environment token, "env-secret".
func NewTokens() *Tokens {
	t := &Tokens{}
	t.list = append(t.list, tokenRow{Token: web.Token{ID: "env", Name: "ci", Prefix: "env-", CreatedAt: time.Now().Add(-72 * time.Hour), FromEnv: true}, plain: "env-secret"})
	return t
}

func (t *Tokens) List(context.Context) ([]web.Token, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]web.Token, len(t.list))
	for i, r := range t.list {
		out[i] = r.Token
	}
	return out, nil
}

func (t *Tokens) Create(_ context.Context, name string) (string, web.Token, error) {
	var b [12]byte
	_, _ = rand.Read(b[:])
	plain := "hyd_" + hex.EncodeToString(b[:])
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	tok := web.Token{ID: fmt.Sprintf("tok%d", t.seq), Name: name, Prefix: plain[:8], CreatedAt: time.Now()}
	t.list = append(t.list, tokenRow{Token: tok, plain: plain})
	return plain, tok, nil
}

func (t *Tokens) Revoke(_ context.Context, id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, r := range t.list {
		if r.ID == id && !r.FromEnv {
			t.list = slices.Delete(t.list, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("token %q: %w", id, core.ErrNotFound)
}

func (t *Tokens) Check(_ context.Context, plain string) (web.Token, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, r := range t.list {
		if r.plain == plain {
			now := time.Now()
			t.list[i].LastUsed = &now
			return r.Token, nil
		}
	}
	return web.Token{}, core.ErrNotFound
}

// ---- System ----

// System reports fixed values.
type System struct{ Info_ web.SystemInfo }

// NewSystem returns plausible info.
func NewSystem() *System {
	return &System{Info_: web.SystemInfo{
		Version: "dev", FFmpeg: "ffmpeg 7.1.1", YtDlp: "2026.11.04", Browser: "connected", LibraryRoot: "/downloads",
		Concurrency: 3, PerHost: 2, PublicURL: "http://localhost:8090",
	}}
}

func (s *System) Info(context.Context) web.SystemInfo { return s.Info_ }

// Deps assembles a full set of fakes, with a login password "hunter2" and a
// userscript containing the {{SERVER_URL}} placeholder.
func Deps() (web.Deps, *Jobs, *Library) {
	jobs, lib := NewJobs(), NewLibrary()
	return web.Deps{
		Jobs: jobs, Rules: NewRules(), Library: lib, Tokens: NewTokens(), System: NewSystem(), Settings: NewSettings(nil, true),
		AdminPassword: "hunter2", SessionKey: bytes.Repeat([]byte("k"), 32), PublicURL: "https://hydra.example.com",
		Userscript: []byte("// ==UserScript==\n// @name hydra\n// ==/UserScript==\nconst SERVER = \"{{SERVER_URL}}\";\n"),
	}, jobs, lib
}
