package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/config"
	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/proxypool"
	"github.com/Battleroid/hls-hydra/internal/proxypool/proxytest"
	"github.com/Battleroid/hls-hydra/internal/queue"
	"github.com/Battleroid/hls-hydra/internal/router"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// These run the real pipeline through the real pool and four fake proxies
// that dial out from their own loopback addresses (127.0.0.6x), so the
// fake site can tell them apart from a direct fetch (127.0.0.1).

const poolRules = `
root: /downloads
rules:
  - name: spread-gated
    match: { path: '^/videos/' }
    dest: 'spread/{{ .id }}.{{ .ext }}'
    pool: spread
  - name: spread-hls
    match: { path: '^/hls/' }
    dest: 'hls/{{ .title }}.{{ .ext }}'
    pool: spread
  - name: bound
    match: { path: '^/bound/' }
    dest: 'bound/{{ .title }}.{{ .ext }}'
    pool: single
  - name: default
    dest: '{{ .host }}/{{ .title | default .job }}.{{ .ext }}'
`

const poolPass = "s3cret-pass"

type poolE2E struct {
	*e2e
	pool  *proxypool.Pool
	fleet []*proxytest.Proxy
}

// poolMod adjusts the pool and config of a newPoolE2E.
type poolMod func(*proxypool.Options, *config.Config)

func newPoolE2E(t *testing.T, rules string, mods ...poolMod) *poolE2E {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	site := testsite.New(t)
	check := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(check.Close)
	roots := x509.NewCertPool()
	roots.AddCert(check.Certificate())

	var fleet []*proxytest.Proxy
	var lines []string
	for i := range 4 {
		opts := []proxytest.Option{proxytest.WithLocalIP(fmt.Sprintf("127.0.0.%d", 60+i)), proxytest.WithAuth("hydra", poolPass)}
		p := proxytest.NewHTTP(t, opts...)
		if i%2 == 1 {
			p = proxytest.NewSOCKS5(t, opts...)
		}
		fleet = append(fleet, p)
		lines = append(lines, p.URL())
	}

	dir := t.TempDir()
	root := filepath.Join(dir, "lib")
	_ = os.MkdirAll(root, 0o755)
	cfg := config.Config{Library: root, YtDlp: "-", ResolveTimeout: 30 * time.Second, SegmentConc: 4,
		PoolDefault: "off", PoolDirect: "fallback", PoolSpread: 4, PoolPerProxy: 2}
	rulesPath := filepath.Join(dir, "rules.yaml")
	if err := os.WriteFile(rulesPath, []byte(rules), 0o644); err != nil {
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
	ctx, cancel := context.WithCancel(context.Background())
	po := proxypool.Options{
		Store: st, CheckURL: check.URL + "/generate_204", TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		PerProxy: cfg.PoolPerProxy, Tick: 20 * time.Millisecond, LeaseWait: 10 * time.Second,
	}
	for _, m := range mods {
		m(&po, &cfg)
	}
	pool, err := proxypool.New(ctx, po)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.AddText(strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	pool.Start(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for pool.Stats().Healthy < 4 {
		if time.Now().After(deadline) {
			t.Fatalf("proxies not healthy: %+v %+v", pool.Stats(), pool.List())
		}
		time.Sleep(10 * time.Millisecond)
	}
	q := queue.New(queue.Options{
		Store: st, Router: routerAdapter(eng, fixedLive(cfg)), Resolve: resolverAdapter(cfg, extractHooks()),
		Download: downloaderAdapter(cfg, fixedLive(cfg)), IsExpired: isExpired, IsPermanent: isPermanent,
		Pool: poolOpener(pool, fixedLive(cfg)), IsIPBound: isIPBound, IsProxyFailure: isProxyFailure,
		Backoff: []time.Duration{50 * time.Millisecond}, MaxAttempts: 2,
	})
	if err := q.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	spreadPieceSize = 128 << 10
	t.Cleanup(func() {
		spreadPieceSize = 0
		q.Close()
		cancel()
		pool.Close()
		_ = st.Close()
	})
	return &poolE2E{e2e: &e2e{t: t, site: site, q: q, root: root}, pool: pool, fleet: fleet}
}

func (e *poolE2E) logs(id string) string {
	ls, _ := e.q.Logs(context.Background(), id, 500)
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.Level + " " + l.Msg + "\n")
	}
	return b.String()
}

func fileSum(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func proxyIPs() map[string]bool {
	m := map[string]bool{}
	for i := range 4 {
		m[fmt.Sprintf("127.0.0.%d", 60+i)] = true
	}
	return m
}

func (e *poolE2E) assertReleased() {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for e.pool.Stats().InUse != 0 {
		if time.Now().After(deadline) {
			e.t.Fatalf("leases not released: %+v", e.pool.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestE2EPoolSpreadDirectAcrossProxies(t *testing.T) {
	e := newPoolE2E(t, poolRules)
	e.fleet[3].CutAfter(60 << 10) // breaks its pieces part-way
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	out := filepath.Join(e.root, filepath.FromSlash(j.DestPath))
	if fileSum(t, out) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("spread download is not byte-identical to the source")
	}
	// Every ranged piece came through a proxy; only the page, the probe and
	// the resolve's validation went direct.
	ips := proxyIPs()
	sources := map[string]bool{}
	for _, r := range e.site.Requests() {
		if r.Path == testsite.PathMedia && r.Header.Get("Range") != "" && r.Method == http.MethodGet && r.Status == http.StatusPartialContent && ips[r.Remote] {
			sources[r.Remote] = true
		}
	}
	if len(sources) != 4 {
		t.Errorf("pieces came from %v, want all four proxies", sources)
	}
	shares := finalMap(t, e, j.ID, fileSize(t, out))
	for _, p := range e.fleet {
		if shares[p.Addr()].Pieces == 0 && shares[p.Addr()].Bytes == 0 {
			t.Errorf("no share for %s: %+v", p.Addr(), shares)
		}
	}
	logs := e.logs(j.ID)
	if !strings.Contains(logs, "proxy pool (spread)") || !strings.Contains(logs, "via "+e.fleet[3].Addr()) {
		t.Errorf("logs lack the pool lines:\n%s", logs)
	}
	if strings.Contains(logs, poolPass) {
		t.Fatalf("proxy password in the job log:\n%s", logs)
	}
	e.assertReleased()
}

func TestE2EPoolSpreadHLSSegments(t *testing.T) {
	e := newPoolE2E(t, poolRules)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathHLSPage), Title: "spread hls"}, core.StatusDone)
	if d := ffprobeDuration(t, filepath.Join(e.root, filepath.FromSlash(j.DestPath))); d < 2 {
		t.Fatalf("output duration %.2f", d)
	}
	ips := proxyIPs()
	segs := map[string]int{}
	for _, r := range e.site.Requests() {
		if strings.HasSuffix(r.Path, ".ts") {
			if !ips[r.Remote] {
				t.Fatalf("segment %s fetched from %s, not a pool proxy", r.Path, r.Remote)
			}
			segs[r.Remote]++
		}
	}
	if len(segs) != 4 {
		t.Errorf("segments came through %v, want all four proxies", segs)
	}
	e.assertReleased()
}

func TestE2EPoolSingleResolveAndDownloadShareTheProxy(t *testing.T) {
	e := newPoolE2E(t, poolRules)
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathBoundPage)}, core.StatusDone)
	if fileSum(t, filepath.Join(e.root, filepath.FromSlash(j.DestPath))) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	seen := map[string]bool{}
	for _, r := range e.site.Requests() {
		if r.Path == testsite.PathBoundPage || r.Path == testsite.PathBoundMedia {
			seen[r.Remote] = true
			if r.Path == testsite.PathBoundMedia && r.Status == http.StatusForbidden {
				t.Errorf("a media request was refused (from %s)", r.Remote)
			}
		}
	}
	if len(seen) != 1 || !proxyIPs()[firstKey(seen)] {
		t.Fatalf("page and media came from %v, want one pool proxy", seen)
	}
	logs := e.logs(j.ID)
	if !strings.Contains(logs, "proxy pool (single): resolving and downloading through 127.0.0.1:") || strings.Contains(logs, poolPass) {
		t.Fatalf("logs:\n%s", logs)
	}
	e.assertReleased()
	var ok int64
	for _, in := range e.pool.List() {
		ok += in.Successes
	}
	if ok <= 4 { // four health checks, plus the download's report
		t.Errorf("the download did not feed the score: %d successes", ok)
	}
}

func TestE2EPoolSpreadFallsBackToSingleOnIPBoundLink(t *testing.T) {
	e := newPoolE2E(t, strings.Replace(poolRules, "pool: single", "pool: spread", 1))
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathBoundPage)}, core.StatusDone)
	if j.Attempts != 1 {
		t.Errorf("fallback took %d attempts", j.Attempts)
	}
	if fileSum(t, filepath.Join(e.root, filepath.FromSlash(j.DestPath))) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	logs := e.logs(j.ID)
	for _, want := range []string{"proxy pool (spread)", "IP-bound", "falling back to single", "proxy pool (single)"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, poolPass) {
		t.Fatal("proxy password in the job log")
	}
	e.assertReleased()
}

func firstKey(m map[string]bool) string {
	for k := range m {
		return k
	}
	return ""
}
