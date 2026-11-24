package router

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/web"
)

// DefaultText is the rule file used when none exists yet: everything goes to
// <host>/<yyyy-mm>/<title>.<ext>.
const DefaultText = `root: /downloads
defaults: { overwrite: rename }
rules:
  - name: default
    dest: '{{ .host }}/{{ now | date "2006-01" }}/{{ .title | default .id | default .job | trunc 120 }}.{{ .ext }}'
`

// PollInterval is how often the engine stats the rule file. inotify is
// unreliable on bind mounts, so mtime+size are polled.
const PollInterval = 2 * time.Second

type fileSig struct {
	mod  time.Time
	size int64
}

// Engine holds the live rule set, reloads it when the file changes, keeps the
// last good set when a reload fails, and implements web.Rules.
type Engine struct {
	path     string
	interval time.Duration

	mu      sync.RWMutex
	rules   *Rules
	loadErr error
	seen    fileSig // signature of the last file content we tried to load
	hasSeen bool

	saveMu sync.Mutex
}

var _ web.Rules = (*Engine)(nil)

// NewEngine loads path. A missing file is not an error: the built-in default
// rules apply until the first Save creates it. An existing but invalid file
// is an error (fail fast at startup; reloads later keep the last good set).
func NewEngine(path string) (*Engine, error) {
	e := &Engine{path: path, interval: PollInterval}
	data, sig, err := e.read()
	switch {
	case errors.Is(err, os.ErrNotExist):
		rs, perr := Parse([]byte(DefaultText))
		if perr != nil {
			return nil, perr
		}
		e.rules = rs
	case err != nil:
		return nil, err
	default:
		rs, perr := Parse(data)
		if perr != nil {
			return nil, perr
		}
		e.rules, e.seen, e.hasSeen = rs, sig, true
	}
	return e, nil
}

// SetInterval changes the poll period (tests). Call before Watch.
func (e *Engine) SetInterval(d time.Duration) { e.interval = d }

func (e *Engine) read() ([]byte, fileSig, error) {
	fi, err := os.Stat(e.path)
	if err != nil {
		return nil, fileSig{}, err
	}
	data, err := os.ReadFile(e.path)
	return data, fileSig{fi.ModTime(), fi.Size()}, err
}

// Watch polls the file until ctx is done. It does not block: it starts a
// goroutine and returns.
func (e *Engine) Watch(ctx context.Context) {
	go func() {
		t := time.NewTicker(e.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = e.Reload()
			}
		}
	}()
}

// Reload re-reads the file if it changed since the last attempt. On a parse
// failure the previous rules stay live and Err reports why. It returns the
// current error state.
func (e *Engine) Reload() error {
	fi, err := os.Stat(e.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return e.Err() // file removed: keep serving what we have
		}
		e.setErr(err)
		return err
	}
	sig := fileSig{fi.ModTime(), fi.Size()}
	e.mu.RLock()
	same := e.hasSeen && sig == e.seen
	e.mu.RUnlock()
	if same {
		return e.Err()
	}
	data, sig, err := e.read()
	if err != nil {
		e.setErr(err)
		return err
	}
	rs, perr := Parse(data)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen, e.hasSeen = sig, true
	if perr != nil {
		e.loadErr = perr
		return perr
	}
	e.rules, e.loadErr = rs, nil
	return nil
}

func (e *Engine) setErr(err error) {
	e.mu.Lock()
	e.loadErr = err
	e.mu.Unlock()
}

// Err is the error from the last failed reload, or nil when the live rules
// match the file.
func (e *Engine) Err() error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.loadErr
}

// Rules returns the live rule set.
func (e *Engine) Rules() *Rules {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.rules
}

// Root is the live library root.
func (e *Engine) Root() string { return e.Rules().Root }

// Match runs phase 1 against the live rules.
func (e *Engine) Match(pageURL *url.URL, title string, vars map[string]string) (*Match, error) {
	return e.Rules().Match(pageURL, title, vars)
}

// Text returns the rule file as it is on disk (so the editor shows a broken
// file for fixing), or the built-in default when there is none.
func (e *Engine) Text() (string, error) {
	data, err := os.ReadFile(e.path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultText, nil
	}
	return string(data), err
}

// Save validates text and, only if valid, atomically replaces the file
// (temp file in the same directory + rename; a single-file bind mount cannot
// be renamed over, so that case falls back to an in-place write).
func (e *Engine) Save(text string) error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	rs, err := Parse([]byte(text))
	if err != nil {
		return err
	}
	if err := writeAtomic(e.path, []byte(text)); err != nil {
		return fmt.Errorf("saving rules: %w", err)
	}
	_, sig, err := e.read()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules, e.loadErr = rs, nil
	if err == nil {
		e.seen, e.hasSeen = sig, true
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".rules-*.tmp")
	if err != nil {
		return inPlace(path, data, err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if mode := fileMode(path); mode != 0 {
		_ = os.Chmod(name, mode)
	} else {
		_ = os.Chmod(name, 0o644)
	}
	if err := os.Rename(name, path); err != nil {
		return inPlace(path, data, err)
	}
	return nil
}

func fileMode(path string) os.FileMode {
	if fi, err := os.Stat(path); err == nil {
		return fi.Mode().Perm()
	}
	return 0
}

// inPlace is the fallback when rename is impossible (bind-mounted file,
// read-only directory with a writable file).
func inPlace(path string, data []byte, cause error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("%w (and in-place write failed: %v)", cause, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Test is a dry run. A non-blank text is tested instead of the live rules.
// vars are used both as client vars (phase 1) and as extraction results
// (phase 2: ext, height, ...). Failures land in RulePreview.Error.
func (e *Engine) Test(text, pageURL, title string, vars map[string]string) web.RulePreview {
	rs := e.Rules()
	if strings.TrimSpace(text) != "" {
		var err error
		if rs, err = Parse([]byte(text)); err != nil {
			return web.RulePreview{Error: err.Error(), Captures: map[string]string{}, Vars: map[string]string{}}
		}
	}
	return Preview(rs, pageURL, title, vars)
}

// Preview renders pageURL against rs without side effects.
func Preview(rs *Rules, pageURL, title string, vars map[string]string) (p web.RulePreview) {
	p.Captures, p.Vars = map[string]string{}, map[string]string{}
	defer func() {
		if r := recover(); r != nil {
			p.Error = fmt.Sprintf("internal error: %v", r)
		}
	}()
	u, err := url.Parse(strings.TrimSpace(pageURL))
	if err != nil || u.Host == "" {
		p.Error = fmt.Sprintf("%q is not an absolute URL", pageURL)
		return p
	}
	m, err := rs.Match(u, title, vars)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	p.Rule, p.Proxy, p.Captures = m.Rule, m.Proxy, m.Captures
	p.Vars = m.Vars()
	extra := map[string]string{"ext": "mp4"}
	for k, v := range vars {
		extra[k] = v
	}
	rel, all, err := m.RenderVars(extra)
	p.Vars = all
	if err != nil {
		p.Error = err.Error()
		return p
	}
	p.Path = rel
	return p
}

// DryRun loads rulesPath and previews pageURL (for `hydra rules test <url>`).
// vars supply extraction results and client vars (ext defaults to mp4). The
// returned error is for an unreadable or invalid rule file or bad URL;
// render problems are reported in RulePreview.Error.
func DryRun(rulesPath, pageURL, title string, vars map[string]string) (web.RulePreview, error) {
	rs, err := Load(rulesPath)
	if err != nil {
		return web.RulePreview{}, err
	}
	p := Preview(rs, pageURL, title, vars)
	return p, nil
}
