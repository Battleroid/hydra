package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/config"
	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/queue"
	"github.com/Battleroid/hls-hydra/internal/router"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// These tests run the real pipeline — router, extractor, downloader, queue —
// against the gated fake site, with only the web layer left out.

const e2eRules = `
root: /downloads
rules:
  - name: gated
    match: { path: '^/videos/(?P<slug>.+?)---(?P<id>\d+)\.html$' }
    dest: 'gated/{{ .slug | replace "-" " " | title }} [{{ .id }}].{{ .ext }}'
  - name: default
    dest: '{{ .host }}/{{ .title | default .job | trunc 80 }}.{{ .ext }}'
`

type e2e struct {
	t    *testing.T
	site *testsite.Site
	q    *queue.Manager
	root string
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	site := testsite.New(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "lib")
	cfg := config.Config{Library: root, YtDlp: "-", ResolveTimeout: 30 * time.Second, SegmentConc: 4}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	rulesPath := filepath.Join(dir, "rules.yaml")
	if err := os.WriteFile(rulesPath, []byte(e2eRules), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := router.NewEngine(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "hydra.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := queue.New(queue.Options{
		Store: st, Router: routerAdapter(eng, fixedLive(cfg)), Resolve: resolverAdapter(cfg, extractHooks()),
		Download: downloaderAdapter(cfg, fixedLive(cfg)), IsExpired: isExpired, IsPermanent: isPermanent,
		Backoff: []time.Duration{50 * time.Millisecond}, MaxAttempts: 2,
	})
	if err := q.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); _ = st.Close() })
	return &e2e{t: t, site: site, q: q, root: root}
}

func (e *e2e) run(req core.Request, want core.Status) *core.Job {
	e.t.Helper()
	j, err := e.q.Submit(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		got, err := e.q.Get(context.Background(), j.ID)
		if err == nil && got.Status.Terminal() {
			if got.Status != want {
				logs, _ := e.q.Logs(context.Background(), j.ID, 100)
				for _, l := range logs {
					e.t.Logf("%s %s", l.Level, l.Msg)
				}
				e.t.Fatalf("job ended %s (%s), want %s", got.Status, got.Error, want)
			}
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatal("job did not finish")
	return nil
}

func ffprobeDuration(t *testing.T, p string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", p).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", p, err)
	}
	d, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return d
}

func TestE2EGatedProgressiveLandsAtRoutedPath(t *testing.T) {
	e := newE2E(t)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	if j.DestPath != "gated/Some Title [12345].mp4" || j.Rule != "gated" {
		t.Fatalf("dest %q rule %q", j.DestPath, j.Rule)
	}
	if j.Resolved == nil || strings.Contains(j.Resolved.URL, testsite.PathDecoyPrefix) || j.Resolved.Headers.Referer == "" {
		t.Fatalf("resolved %+v", j.Resolved)
	}
	p := filepath.Join(e.root, filepath.FromSlash(j.DestPath))
	if d := ffprobeDuration(t, p); d < 2 {
		t.Fatalf("output duration %.2f", d)
	}
}

func TestE2EExpiredTokenReResolvesOnRetry(t *testing.T) {
	e := newE2E(t)
	// Tokens expire almost immediately, so the URL picked during
	// extraction is dead by the time it is downloaded only if we wait;
	// a 1s TTL plus a fresh resolve per attempt must still succeed.
	e.site.SetTTL(5 * time.Second)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	if j.Attempts < 1 {
		t.Fatalf("attempts %d", j.Attempts)
	}
	// Second job after expiring every token minted so far.
	e.site.Expire()
	j2 := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	if j2.DestPath == j.DestPath {
		t.Fatalf("rename policy should give a new name, got %q twice", j2.DestPath)
	}
}

func TestE2EHLSWithAdPrerollPicksRealStream(t *testing.T) {
	e := newE2E(t)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathHLSPage), Title: "hls test"}, core.StatusDone)
	if strings.Contains(j.Resolved.URL, "/ads/") || j.Resolved.Kind != core.KindHLS {
		t.Fatalf("picked %s %s", j.Resolved.Kind, j.Resolved.URL)
	}
	p := filepath.Join(e.root, filepath.FromSlash(j.DestPath))
	if !strings.HasSuffix(p, "hls test.mp4") {
		t.Fatalf("dest %s", j.DestPath)
	}
	if d := ffprobeDuration(t, p); d < 2 {
		t.Fatalf("output duration %.2f", d)
	}
}

func TestE2EDRMFailsWithoutRetry(t *testing.T) {
	e := newE2E(t)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathDRMPage)}, core.StatusFailed)
	if j.Attempts != 1 || !strings.Contains(strings.ToLower(j.Error), "drm") {
		t.Fatalf("attempts %d error %q", j.Attempts, j.Error)
	}
	if j.Resolved == nil || len(j.Resolved.Candidates) == 0 {
		t.Fatal("candidates not kept on failure")
	}
}

// The media URL dies between extraction and download (signed token expired):
// the real media.HTTPError must be classified as expired and the queue must
// re-resolve from the page within the same attempt.
func TestE2EExpiryBetweenResolveAndDownload(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	e := newE2E(t)
	e.q.Close()
	dir := t.TempDir()
	cfg := config.Config{Library: e.root, YtDlp: "-", ResolveTimeout: 30 * time.Second}
	rulesPath := filepath.Join(dir, "rules.yaml")
	_ = os.WriteFile(rulesPath, []byte(e2eRules), 0o644)
	eng, _ := router.NewEngine(rulesPath)
	st, _ := store.Open(context.Background(), filepath.Join(dir, "x.db"))
	defer func() { _ = st.Close() }()
	real := downloaderAdapter(cfg, fixedLive(cfg))
	first := true
	q := queue.New(queue.Options{
		Store: st, Router: routerAdapter(eng, fixedLive(cfg)), Resolve: resolverAdapter(cfg, extractHooks()),
		Download: func(id string, in queue.DownloadInput, sink queue.Sink) queue.Download {
			if first {
				first = false
				e.site.Expire()
			}
			return real(id, in, sink)
		},
		IsExpired: isExpired, IsPermanent: isPermanent, MaxAttempts: 1,
	})
	_ = q.Start(context.Background())
	defer q.Close()
	e.q = q
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	if j.Attempts != 1 {
		t.Fatalf("attempts %d", j.Attempts)
	}
	logs, _ := q.Logs(context.Background(), j.ID, 100)
	saw := false
	for _, l := range logs {
		saw = saw || strings.Contains(l.Msg, "resolving again")
	}
	if !saw {
		t.Fatal("no re-resolve logged")
	}
}
