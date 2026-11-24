package router

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/web"
)

var _ web.Rules = (*Engine)(nil)

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bump moves the file's mtime forward so polling sees a change even on
// filesystems with coarse timestamps.
func bump(t *testing.T, p string) {
	t.Helper()
	future := time.Now().Add(time.Duration(bumpN()) * time.Minute)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
}

var n int

func bumpN() int { n++; return n }

const ruleA = "rules:\n  - name: default\n    dest: 'a/{{ .title }}.{{ .ext }}'\n"
const ruleB = "rules:\n  - name: default\n    dest: 'b/{{ .title }}.{{ .ext }}'\n"

func engineAt(t *testing.T, content string) (*Engine, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rules.yaml")
	if content != "" {
		writeFile(t, p, content)
	}
	e, err := NewEngine(p)
	if err != nil {
		t.Fatal(err)
	}
	return e, p
}

func pathFor(t *testing.T, e *Engine) string {
	t.Helper()
	m, err := e.Match(&url.URL{Scheme: "https", Host: "h.com", Path: "/"}, "T", nil)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := m.Render(map[string]string{"ext": "mp4"})
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestHotReloadKeepsLastGood(t *testing.T) {
	e, p := engineAt(t, ruleA)
	if got := pathFor(t, e); got != "a/T.mp4" {
		t.Fatal(got)
	}

	writeFile(t, p, ruleB)
	bump(t, p)
	if err := e.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := pathFor(t, e); got != "b/T.mp4" {
		t.Fatalf("after reload: %q", got)
	}

	// Broken edit: last good stays live, error is exposed, Text shows the file.
	writeFile(t, p, "rules: [")
	bump(t, p)
	if err := e.Reload(); err == nil || e.Err() == nil {
		t.Fatal("want reload error")
	}
	if got := pathFor(t, e); got != "b/T.mp4" {
		t.Fatalf("bad reload dropped the good rules: %q", got)
	}
	if txt, _ := e.Text(); txt != "rules: [" {
		t.Fatalf("Text()=%q", txt)
	}
	// Unchanged broken file keeps the error without re-parsing churn.
	if err := e.Reload(); err == nil {
		t.Fatal("error should persist while file is unchanged")
	}

	// Fix it: error clears.
	writeFile(t, p, ruleA)
	bump(t, p)
	if err := e.Reload(); err != nil || e.Err() != nil {
		t.Fatalf("err=%v", err)
	}
	if got := pathFor(t, e); got != "a/T.mp4" {
		t.Fatal(got)
	}

	// Deleting the file keeps serving.
	_ = os.Remove(p)
	_ = e.Reload()
	if got := pathFor(t, e); got != "a/T.mp4" {
		t.Fatal(got)
	}
}

func TestWatchPolls(t *testing.T) {
	e, p := engineAt(t, ruleA)
	e.SetInterval(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Watch(ctx)
	writeFile(t, p, ruleB)
	bump(t, p)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pathFor(t, e) == "b/T.mp4" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("watcher never picked up the change")
}

func TestNewEngineMissingFileUsesDefault(t *testing.T) {
	e, p := engineAt(t, "")
	txt, err := e.Text()
	if err != nil || txt != DefaultText {
		t.Fatalf("%q %v", txt, err)
	}
	if got := pathFor(t, e); !strings.HasPrefix(got, "h.com/") || !strings.HasSuffix(got, "T.mp4") {
		t.Fatal(got)
	}
	if err := e.Save(ruleB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
}

func TestNewEngineInvalidFileFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rules.yaml")
	writeFile(t, p, "rules: [")
	if _, err := NewEngine(p); err == nil {
		t.Fatal("want error")
	}
}

func TestSaveAtomicAndValidating(t *testing.T) {
	e, p := engineAt(t, ruleA)
	before, _ := os.ReadFile(p)

	for _, bad := range []string{"rules: [", "rules:\n  - name: x\n    match: {host: a}\n    dest: y\n", "", "rules:\n  - name: default\n    dest: '{{ nope }}'\n"} {
		if err := e.Save(bad); err == nil {
			t.Fatalf("Save(%q) accepted", bad)
		}
		after, _ := os.ReadFile(p)
		if string(after) != string(before) {
			t.Fatalf("invalid save modified the file: %q", after)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("leftover temp files: %v", entries)
	}

	if err := e.Save(ruleB); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != ruleB {
		t.Fatalf("file=%q", got)
	}
	if got := pathFor(t, e); got != "b/T.mp4" {
		t.Fatalf("live rules not updated: %q", got)
	}
	// The poll after a Save must not see a "change".
	if err := e.Reload(); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("leftover temp files: %v", entries)
	}
}

func TestSaveErrorHasLine(t *testing.T) {
	e, _ := engineAt(t, ruleA)
	err := e.Save("rules:\n  - name: a\n    match: {path: '('}\n    dest: x\n  - name: default\n    dest: x\n")
	if err == nil || !strings.Contains(err.Error(), `rule #1 "a" (line 2)`) {
		t.Fatalf("err=%v", err)
	}
}

func TestTestDryRun(t *testing.T) {
	e, p := engineAt(t, ruleA)
	live := e.Test("", "https://h.com/x", "Hi", map[string]string{"ext": "webm"})
	if live.Error != "" || live.Path != "a/Hi.webm" || live.Rule != "default" {
		t.Fatalf("%+v", live)
	}
	unsaved := e.Test(ruleB, "https://h.com/x", "Hi", nil)
	if unsaved.Error != "" || unsaved.Path != "b/Hi.mp4" {
		t.Fatalf("%+v", unsaved)
	}
	if got, _ := os.ReadFile(p); string(got) != ruleA {
		t.Fatal("Test wrote the file")
	}
	if got := pathFor(t, e); got != "a/T.mp4" {
		t.Fatal("Test changed live rules")
	}
	bad := e.Test("rules: [", "https://h.com/x", "Hi", nil)
	if bad.Error == "" || bad.Path != "" || bad.Captures == nil || bad.Vars == nil {
		t.Fatalf("%+v", bad)
	}
	if r := e.Test("", "::nonsense", "Hi", nil); r.Error == "" {
		t.Fatal("want url error")
	}
	if r := e.Test("   \n", "https://h.com/x", "Hi", nil); r.Path != "a/Hi.mp4" {
		t.Fatalf("blank text should test live rules: %+v", r)
	}
	cap := e.Test("rules:\n  - name: c\n    match: {path: '/(?P<k>[a-z]+)$'}\n    dest: '{{.k}}'\n  - name: default\n    dest: x\n", "https://h.com/abc", "", nil)
	if cap.Captures["k"] != "abc" || cap.Path != "abc.mp4" {
		t.Fatalf("%+v", cap)
	}
}

func TestDryRun(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rules.yaml")
	writeFile(t, p, captureRules)
	prev, err := DryRun(p, "https://www.example.com/videos/jane-doe--john-roe---a-sample-video---48213.html", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if prev.Path != "videos/example/Jane Doe & John Roe A Sample Video [48213].mp4" || prev.Proxy != "socks5://vpn:1080" {
		t.Fatalf("%+v", prev)
	}
	if _, err := DryRun(filepath.Join(t.TempDir(), "none.yaml"), "https://a.com", "", nil); err == nil {
		t.Fatal("want error for missing file")
	}
}
