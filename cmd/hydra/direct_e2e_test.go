package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/config"
	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/media"
	"github.com/Battleroid/hls-hydra/internal/proxypool"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// Direct-connection modes against the real pipeline: the fake site tells a
// direct fetch (127.0.0.1) from the pool proxies (127.0.0.6x).

func directMode(mode string) poolMod {
	return func(_ *proxypool.Options, c *config.Config) { c.PoolDirect = mode }
}

func shortLeaseWait(o *proxypool.Options, _ *config.Config) { o.LeaseWait = time.Second }

// partRange is a download part's Range: both ends given, at most one part
// (the resolve's validation and probes ask for open or tiny ranges).
var partRange = regexp.MustCompile(`^bytes=(\d+)-(\d+)$`)

// rangedBytes sums the media bytes the site served for path as download
// parts, by client.
func rangedBytes(site *testsite.Site, path string) map[string]int64 {
	out := map[string]int64{}
	for _, r := range site.Requests() {
		m := partRange.FindStringSubmatch(r.Header.Get("Range"))
		if m == nil {
			continue
		}
		a, _ := strconv.ParseInt(m[1], 10, 64)
		b, _ := strconv.ParseInt(m[2], 10, 64)
		if b-a+1 > spreadPieceSize || (a == 0 && b == 4095) { // not a part: the validation's sniff
			continue
		}
		if r.Path == path && r.Method == http.MethodGet && r.Status == http.StatusPartialContent {
			out[r.Remote] += r.Bytes
		}
	}
	return out
}

// finalMap checks a finished spread download's piece map: every part done,
// and the carriers' shares add up to the file.
func finalMap(t *testing.T, e *poolE2E, id string, size int64) map[string]core.CarrierShare {
	t.Helper()
	m, err := e.q.Pieces(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Final || len(m.Tracks) != 1 || strings.Trim(m.Tracks[0].Cells, "dr") != "" || len(m.Tracks[0].Active) != 0 {
		t.Fatalf("final map %+v", m)
	}
	var sum int64
	out := map[string]core.CarrierShare{}
	for _, c := range m.Carriers {
		sum += c.Bytes
		out[c.Carrier] = c
	}
	if sum != size {
		t.Fatalf("carrier shares add up to %d, the file is %d: %+v", sum, size, m.Carriers)
	}
	return out
}

func fileSize(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// Spread, fallback: the leased proxies all die; the pieces they cannot carry
// go direct, and the file is whole.
func TestE2EDirectFallbackWhenEveryProxyDies(t *testing.T) {
	e := newPoolE2E(t, poolRules, shortLeaseWait)
	for _, p := range e.fleet {
		p.SetDown(true)
	}
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	out := filepath.Join(e.root, filepath.FromSlash(j.DestPath))
	if fileSum(t, out) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	by := rangedBytes(e.site, testsite.PathMedia)
	if by["127.0.0.1"] < fileSize(t, out) {
		t.Errorf("direct carried %d bytes of %d: %v", by["127.0.0.1"], fileSize(t, out), by)
	}
	if shares := finalMap(t, e, j.ID, fileSize(t, out)); shares[core.CarrierDirect].Bytes != fileSize(t, out) {
		t.Errorf("shares %+v", shares)
	}
	logs := e.logs(j.ID)
	if strings.Count(logs, "continuing direct for the pieces they cannot carry") != 1 || !strings.Contains(logs, "direct connection carried") {
		t.Errorf("logs:\n%s", logs)
	}
	if strings.Contains(logs, poolPass) {
		t.Fatal("proxy password in the job log")
	}
	e.assertReleased()
}

// Spread, fallback, and nothing to lease at all: the job runs direct
// instead of failing with no healthy proxy.
func TestE2EDirectFallbackWithNothingToLease(t *testing.T) {
	e := newPoolE2E(t, poolRules)
	for _, in := range e.pool.List() {
		if err := e.pool.SetDisabled(in.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	if fileSum(t, filepath.Join(e.root, filepath.FromSlash(j.DestPath))) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	if logs := e.logs(j.ID); !strings.Contains(logs, "so this job runs direct") {
		t.Errorf("logs:\n%s", logs)
	}
}

// never: the same dead proxies fail the job, as before direct modes.
func TestE2EDirectNeverFailsWhenProxiesDie(t *testing.T) {
	e := newPoolE2E(t, poolRules, shortLeaseWait, directMode("never"))
	for _, p := range e.fleet {
		p.SetDown(true)
	}
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusFailed)
	if by := rangedBytes(e.site, testsite.PathMedia); by["127.0.0.1"] > 0 {
		t.Errorf("direct carried %d media bytes under direct: never", by["127.0.0.1"])
	}
	if !strings.Contains(j.Error, "pool") {
		t.Errorf("error %q", j.Error)
	}
	e.assertReleased()
}

// mix: the direct connection is one more carrier next to the proxies.
func TestE2EDirectMixSharesThePieces(t *testing.T) {
	e := newPoolE2E(t, poolRules, directMode("mix"))
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathLux)}, core.StatusDone)
	out := filepath.Join(e.root, filepath.FromSlash(j.DestPath))
	if fileSum(t, out) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	var proxied int64
	by := rangedBytes(e.site, testsite.PathMedia)
	for ip, n := range by {
		if proxyIPs()[ip] {
			proxied += n
		}
	}
	if by["127.0.0.1"] == 0 || proxied == 0 {
		t.Fatalf("direct carried %d, proxies %d: %v", by["127.0.0.1"], proxied, by)
	}
	shares := finalMap(t, e, j.ID, fileSize(t, out))
	if shares[core.CarrierDirect].Bytes != by["127.0.0.1"] || len(shares) < 2 {
		t.Errorf("shares %+v, site saw %v", shares, by)
	}
	if logs := e.logs(j.ID); !strings.Contains(logs, "and the direct connection (direct: mix)") || !strings.Contains(logs, "direct connection carried") {
		t.Errorf("logs:\n%s", logs)
	}
	e.assertReleased()
}

// single, fallback: the link is bound to the proxy that fetched the page,
// and the proxy dies part-way. The job resolves again directly (a new link,
// bound to this server) and resumes: the finished parts are not fetched
// again.
func TestE2EDirectFallbackSingleResolvesAgainAndResumes(t *testing.T) {
	e := newPoolE2E(t, poolRules)
	media.SetBandwidthLimit(768) // KiB/s: slow enough to stop the proxy mid-file
	t.Cleanup(func() { media.SetBandwidthLimit(0) })
	full := fileSize(t, e.site.FixturePath("full.mp4"))
	killed := make(chan struct{})
	go func() {
		defer close(killed)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var viaProxy int64
			for ip, n := range rangedBytes(e.site, testsite.PathBoundMedia) {
				if proxyIPs()[ip] {
					viaProxy += n
				}
			}
			if viaProxy >= full/3 {
				for _, p := range e.fleet {
					p.Close()
				}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	j := e.run(core.Request{PageURL: e.site.Page(testsite.PathBoundPage)}, core.StatusDone)
	<-killed
	if fileSum(t, filepath.Join(e.root, filepath.FromSlash(j.DestPath))) != fileSum(t, e.site.FixturePath("full.mp4")) {
		t.Fatal("output differs from the source")
	}
	by := rangedBytes(e.site, testsite.PathBoundMedia)
	if d := by["127.0.0.1"]; d == 0 || d >= full {
		t.Errorf("the direct leg fetched %d of %d bytes: want some, and less than the file (a resume): %v", d, full, by)
	}
	pages := 0
	for _, r := range e.site.Requests() {
		if r.Path == testsite.PathBoundPage && r.Remote == "127.0.0.1" {
			pages++
		}
	}
	if pages != 1 {
		t.Errorf("the page was fetched directly %d times, want 1 (the re-resolve)", pages)
	}
	logs := e.logs(j.ID)
	for _, want := range []string{"proxy pool (single)", "resolving the page again directly", "resuming:"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	if j.Attempts != 1 {
		t.Errorf("took %d attempts", j.Attempts)
	}
	e.assertReleased()
}

// The real queue's pieces events, replayed as the browser does (fetch the
// map on a reset or a gap, apply the deltas that fit), end at the final map.
func TestE2EPieceDeltasRebuildTheFinalMap(t *testing.T) {
	e := newPoolE2E(t, poolRules, directMode("mix"))
	media.SetBandwidthLimit(1024) // KiB/s: a few seconds, so the report loop sends deltas between the reset and the end
	t.Cleanup(func() { media.SetBandwidthLimit(0) })
	events, stop := e.q.Subscribe()
	defer stop()
	type result struct {
		m              *core.PieceMap
		applied, fetch int
	}
	want := make(chan string, 1)
	got := make(chan result, 1)
	go func() {
		id := <-want
		var r result
		for ev := range events {
			if ev.Type != "pieces" || ev.JobID != id || ev.Pieces == nil {
				continue
			}
			if r.m != nil && core.ApplyPieces(r.m, ev.Pieces) {
				r.applied++
			} else if m, err := e.q.Pieces(context.Background(), id); err == nil {
				r.m = m
				r.fetch++
			}
			if ev.Pieces.Final {
				got <- r
				return
			}
		}
	}()
	j, err := e.q.Submit(context.Background(), core.Request{PageURL: e.site.Page(testsite.PathLux)})
	if err != nil {
		t.Fatal(err)
	}
	want <- j.ID
	var r result
	select {
	case r = <-got:
	case <-time.After(60 * time.Second):
		t.Fatal("no final pieces event")
	}
	final, err := e.q.Pieces(context.Background(), j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.applied == 0 {
		t.Fatalf("no delta applied (%d fetches): the queue sent only resets", r.fetch)
	}
	if r.m.Seq != final.Seq || r.m.Tracks[0].Cells != final.Tracks[0].Cells || !r.m.Final || len(r.m.Carriers) != len(final.Carriers) {
		t.Fatalf("replayed map differs from the final one:\n%+v\n%+v", r.m, final)
	}
	for i := range final.Carriers {
		if r.m.Carriers[i] != final.Carriers[i] {
			t.Fatalf("carrier %d: %+v vs %+v", i, r.m.Carriers[i], final.Carriers[i])
		}
	}
	t.Logf("%d deltas applied, %d fetches", r.applied, r.fetch)
}
