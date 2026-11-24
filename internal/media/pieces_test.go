package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/proxypool/proxytest"
)

// testChooser is a minimal ProxyChooser: least-loaded first, never the proxy
// the piece's previous try used when another exists, at most perProxy tries
// in flight per proxy.
type testChooser struct {
	proxies  []string
	perProxy int

	mu       sync.Mutex
	cond     *sync.Cond
	inflight map[string]int
	maxSeen  map[string]int
	picks    map[string]int
	last     map[int]string
	oks      map[string]int
	fails    map[string][]int
}

func newTestChooser(perProxy int, proxies ...*proxytest.Proxy) *testChooser {
	c := &testChooser{perProxy: perProxy, inflight: map[string]int{}, maxSeen: map[string]int{}, picks: map[string]int{},
		last: map[int]string{}, oks: map[string]int{}, fails: map[string][]int{}}
	for _, p := range proxies {
		c.proxies = append(c.proxies, p.URL())
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *testChooser) Width() int { return len(c.proxies) * c.perProxy }

func (c *testChooser) Pick(ctx context.Context, piece, attempt int) (string, func(bool, int64, int), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		best := ""
		for _, p := range c.proxies {
			if c.inflight[p] >= c.perProxy || (p == c.last[piece] && len(c.proxies) > 1) {
				continue
			}
			if best == "" || c.inflight[p] < c.inflight[best] || (c.inflight[p] == c.inflight[best] && c.picks[p] < c.picks[best]) {
				best = p
			}
		}
		if best != "" {
			c.inflight[best]++
			c.picks[best]++
			c.maxSeen[best] = max(c.maxSeen[best], c.inflight[best])
			c.last[piece] = best
			once := sync.Once{}
			return best, func(ok bool, _ int64, status int) {
				once.Do(func() {
					c.mu.Lock()
					c.inflight[best]--
					if ok {
						c.oks[best]++
					} else if status != PieceCanceled {
						c.fails[best] = append(c.fails[best], status)
					}
					c.cond.Broadcast()
					c.mu.Unlock()
				})
			}, nil
		}
		c.cond.Wait()
	}
}

// mediaBlob is n random bytes that start like an mp4.
func mediaBlob(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	copy(b, "\x00\x00\x00\x18ftypisom")
	return b
}

// rangeServer serves blob at /file.mp4 with Range support and records the
// source address and Cookie of every GET.
type rangeServer struct {
	*httptest.Server
	mu      sync.Mutex
	sources map[string]int
	cookies []string
	deny    func(r *http.Request) bool
}

func newRangeServer(t *testing.T, blob []byte) *rangeServer {
	rs := &rangeServer{sources: map[string]int{}}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		rs.mu.Lock()
		if r.Method == http.MethodGet {
			rs.sources[host]++
			rs.cookies = append(rs.cookies, r.Header.Get("Cookie"))
		}
		deny := rs.deny
		rs.mu.Unlock()
		if deny != nil && deny(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "file.mp4", time.Time{}, bytes.NewReader(blob))
	}))
	t.Cleanup(rs.Close)
	return rs
}

func sha(b []byte) [32]byte { return sha256.Sum256(b) }

func TestSpreadDirectAcrossProxiesWithRetry(t *testing.T) {
	blob := mediaBlob(t, 3<<20+12345)
	srv := newRangeServer(t, blob)
	fleet := proxytest.Fleet(t, 4, 20)
	fleet[2].CutAfter(4 << 10) // breaks every piece mid-way, the short last one too
	ch := newTestChooser(2, fleet...)

	out := t.TempDir()
	res, sink := runJob(t, Spec{
		Kind: core.KindDirect, URL: srv.URL + "/file.mp4", OutputDir: out, Filename: "f", Ext: "mp4",
		Headers: core.Headers{Cookie: "sid=secret"},
		Pieces:  ch, PieceSize: 256 << 10, RetryBackoff: time.Millisecond,
	})
	got, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if sha(got) != sha(blob) {
		t.Fatalf("output differs: %d bytes vs %d", len(got), len(blob))
	}
	for i, p := range fleet {
		if p.Bytes() == 0 {
			t.Errorf("proxy %d carried no bytes", i)
		}
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.fails[fleet[2].URL()]) == 0 {
		t.Errorf("the cutting proxy reported no failures: %v", ch.fails)
	}
	if ch.oks[fleet[2].URL()] != 0 {
		t.Errorf("the cutting proxy completed %d pieces", ch.oks[fleet[2].URL()])
	}
	for p, n := range ch.maxSeen {
		if n > 2 {
			t.Errorf("%s had %d pieces in flight (cap 2)", p, n)
		}
	}
	// The pieces came from the proxies' own addresses, never 127.0.0.1
	// (the probe is the job's own route and is a HEAD).
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.sources) < 4 {
		t.Errorf("pieces came from %v", srv.sources)
	}
	for _, c := range srv.cookies {
		if c != "" {
			t.Fatalf("a plain-HTTP piece through a pool proxy carried Cookie %q", c)
		}
	}
	mustContain(t, strings.Join(sink.logs, "\n"), "via "+fleet[2].Addr())
}

func TestSpreadHLSSegmentsByteIdentical(t *testing.T) {
	const n = 16
	segs := make([][]byte, n)
	var want []byte
	mux := http.NewServeMux()
	for i := range n {
		b := make([]byte, 188*40)
		_, _ = rand.Read(b)
		for k := 0; k < len(b); k += 188 {
			b[k] = 0x47 // TS sync bytes, so the plain-HTTP check passes
		}
		segs[i] = b
		want = append(want, b...)
		mux.HandleFunc(fmt.Sprintf("/seg/%d.ts", i), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(b)
		})
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	fleet := proxytest.Fleet(t, 4, 30)
	fleet[1].CutAfter(3000) // fails inside its first segment
	ch := newTestChooser(1, fleet...)
	j := testJob(t, Spec{Kind: core.KindHLS, URL: srv.URL + "/seg/0.ts", Pieces: ch, SegmentConcurrency: 2})
	f, err := newJobFetcher(j)
	if err != nil {
		t.Fatal(err)
	}
	defer j.pieces.close()
	run := make([]hlsSegment, n)
	for i := range run {
		run[i] = hlsSegment{URL: fmt.Sprintf("%s/seg/%d.ts", srv.URL, i), Seq: uint64(i)}
	}
	dest := filepath.Join(t.TempDir(), "video.part")
	if err := writeRun(j, f, newKeyCache(), run, dest); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if sha(got) != sha(want) {
		t.Fatalf("output differs (%d vs %d bytes)", len(got), len(want))
	}
	if j.pieces.width() != 4 {
		t.Errorf("width %d, want leases x per-proxy = 4", j.pieces.width())
	}
	for i, p := range fleet {
		if p.Bytes() == 0 {
			t.Errorf("proxy %d carried no bytes", i)
		}
	}
	if len(ch.fails[fleet[1].URL()]) == 0 {
		t.Error("the cutting proxy reported no failures")
	}
	if got := j.bytesDone.Load(); got != int64(len(want)) {
		t.Errorf("bytes counted %d, want %d (failed tries must be uncounted)", got, len(want))
	}
}

func TestSpreadStalledProxyTimesOut(t *testing.T) {
	blob := mediaBlob(t, 1<<20)
	srv := newRangeServer(t, blob)
	fleet := proxytest.Fleet(t, 2, 40)
	fleet[0].SetStall(true)
	ch := newTestChooser(2, fleet...)
	start := time.Now()
	res, _ := runJob(t, Spec{
		Kind: core.KindDirect, URL: srv.URL + "/file.mp4", OutputDir: t.TempDir(), Filename: "f", Ext: "mp4",
		Pieces: ch, PieceSize: 256 << 10, PieceTimeout: 300 * time.Millisecond, RetryBackoff: time.Millisecond,
	})
	got, _ := os.ReadFile(res.Path)
	if sha(got) != sha(blob) {
		t.Fatal("output differs")
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	if ch.oks[fleet[0].URL()] != 0 || len(ch.fails[fleet[0].URL()]) == 0 {
		t.Fatalf("stalled proxy: oks=%d fails=%v", ch.oks[fleet[0].URL()], ch.fails[fleet[0].URL()])
	}
}

func TestSpreadIPBoundLink(t *testing.T) {
	blob := mediaBlob(t, 1<<20)
	srv := newRangeServer(t, blob)
	// The link only works from the address that "resolved" it: 127.0.0.1.
	srv.deny = func(r *http.Request) bool {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		return host != "127.0.0.1"
	}
	fleet := proxytest.Fleet(t, 3, 50)
	j := NewJob("t", Spec{
		Kind: core.KindDirect, URL: srv.URL + "/file.mp4", OutputDir: t.TempDir(), Filename: "f", Ext: "mp4",
		Pieces: newTestChooser(1, fleet...), PieceSize: 256 << 10, RetryBackoff: time.Millisecond,
	}, &recSink{})
	_, err := j.Run(context.Background())
	if !errors.Is(err, ErrIPBound) {
		t.Fatalf("err = %v, want ErrIPBound", err)
	}
	var he *HTTPError
	if !errors.As(err, &he) && !strings.Contains(err.Error(), "403") {
		t.Fatalf("err %v does not say 403", err)
	}
}

func TestSpreadRejectsWrongRangeAndForeignBytes(t *testing.T) {
	blob := mediaBlob(t, 600<<10)
	honest := newRangeServer(t, blob)
	// A "proxy" that answers every range with the wrong Content-Range.
	liar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-9/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer liar.Close()
	good := proxytest.NewHTTP(t)
	ch := &testChooser{perProxy: 2, proxies: []string{"http://" + liar.Listener.Addr().String(), good.URL()},
		inflight: map[string]int{}, maxSeen: map[string]int{}, picks: map[string]int{}, last: map[int]string{}, oks: map[string]int{}, fails: map[string][]int{}}
	ch.cond = sync.NewCond(&ch.mu)
	res, _ := runJob(t, Spec{
		Kind: core.KindDirect, URL: honest.URL + "/file.mp4", OutputDir: t.TempDir(), Filename: "f", Ext: "mp4",
		Pieces: ch, PieceSize: 128 << 10, RetryBackoff: time.Millisecond,
	})
	got, _ := os.ReadFile(res.Path)
	if sha(got) != sha(blob) {
		t.Fatal("output differs")
	}
	if ch.oks[ch.proxies[0]] != 0 || len(ch.fails[ch.proxies[0]]) == 0 {
		t.Fatalf("lying proxy: oks=%d fails=%v", ch.oks[ch.proxies[0]], ch.fails[ch.proxies[0]])
	}
}

func TestPieceCredentialScope(t *testing.T) {
	ps := &pieceSet{credHost: "media.site.test"}
	for raw, want := range map[string]bool{
		"https://media.site.test/a.ts":     true,
		"https://cdn.media.site.test/a.ts": true,
		"http://media.site.test/a.ts":      false,
		"https://other.test/a.ts":          false,
	} {
		u, _ := url.Parse(raw)
		if got := ps.credsOK(u); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
	if !looksLikeMedia([]byte("\x00\x00\x00\x18ftypisom")) || looksLikeMedia([]byte("<html><body>")) {
		t.Fatal("looksLikeMedia")
	}
	if s, e, tot, ok := parseContentRange("bytes 10-19/100"); !ok || s != 10 || e != 19 || tot != 100 {
		t.Fatal("parseContentRange")
	}
}

// A link that expires mid-download is refused through every proxy: that is
// the link's doing, so the piece stops with the HTTP error (the queue
// resolves again) and no proxy is charged for it.
func TestSpreadExpiredLinkIsNotTheProxies(t *testing.T) {
	blob := mediaBlob(t, 2<<20)
	srv := newRangeServer(t, blob)
	var mu sync.Mutex
	served := 0
	srv.deny = func(r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			return false
		}
		served++
		return served > 3 // the token dies after three parts
	}
	fleet := proxytest.Fleet(t, 3, 70)
	ch := newTestChooser(1, fleet...)
	j := NewJob("t", Spec{
		Kind: core.KindDirect, URL: srv.URL + "/file.mp4", OutputDir: t.TempDir(), Filename: "f", Ext: "mp4",
		Pieces: ch, PieceSize: 256 << 10, RetryBackoff: time.Millisecond,
	}, &recSink{})
	_, err := j.Run(context.Background())
	var he *HTTPError
	if errors.Is(err, ErrIPBound) || !errors.As(err, &he) || he.Status != http.StatusForbidden {
		t.Fatalf("err = %v, want the 403 (expired), not IP-bound", err)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	for p, fails := range ch.fails {
		for _, s := range fails {
			if s == http.StatusForbidden {
				t.Fatalf("%s was charged a 403 for an expired link: %v", p, fails)
			}
		}
	}
}
