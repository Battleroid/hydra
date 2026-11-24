package media

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Bug 1: relative URIs resolve against the URL the playlist was finally
// served from, not the one requested.
func TestPlaylistResolvesAgainstRedirectedURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/watch/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/edge/tok123/master.m3u8", http.StatusFound)
	})
	mux.HandleFunc("/edge/tok123/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=640x360\nv/index.m3u8\n")
	})
	mux.HandleFunc("/edge/tok123/v/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"../k.bin\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1,\ns0.m4s\n#EXT-X-ENDLIST\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	j := testJob(t, Spec{})
	ch, err := resolveHLSMedia(j, testFetcher(t, 0), srv.URL+"/watch/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	seg := ch.pl.Segments[0]
	if want := srv.URL + "/edge/tok123/v/s0.m4s"; seg.URL != want {
		t.Errorf("segment = %s, want %s", seg.URL, want)
	}
	if want := srv.URL + "/edge/tok123/v/init.mp4"; seg.Init.URL != want {
		t.Errorf("init = %s, want %s", seg.Init.URL, want)
	}
	if want := srv.URL + "/edge/tok123/k.bin"; seg.Key.URI != want {
		t.Errorf("key = %s, want %s", seg.Key.URI, want)
	}
}

// cutOnce serves body, except that the first request for it sends half and
// then drops the connection.
func cutOnce(body []byte, hits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Content-Type", "video/mp2t")
		if hits.Add(1) == 1 {
			_, _ = w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = w.Write(body)
	}
}

// Bug 2: a body that breaks mid-read is retried, and the bytes from the
// broken attempt are taken back out of the progress count.
func TestSegmentBodyCutIsRetried(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), 5000)
	var hits atomic.Int32
	srv := httptest.NewServer(cutOnce(body, &hits))
	defer srv.Close()

	f := testFetcher(t, 2)
	var counted atomic.Int64
	f.onBytes = func(n int) { counted.Add(int64(n)) }
	got, err := f.bytes(context.Background(), srv.URL+"/s.ts", "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("got %d bytes, want %d", len(got), len(body))
	}
	if hits.Load() != 2 {
		t.Errorf("%d requests, want 2", hits.Load())
	}
	if counted.Load() != int64(len(body)) {
		t.Errorf("progress counted %d bytes, want %d", counted.Load(), len(body))
	}
}

// Bug 2: a 200 HTML page in place of a segment is an error, not media.
func TestHTMLSegmentRejected(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/sniffed.ts" {
			w.Header().Set("Content-Type", "application/octet-stream")
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		_, _ = fmt.Fprint(w, "<!DOCTYPE html><html><body>Access denied</body></html>")
	}))
	defer srv.Close()

	f := testFetcher(t, 1)
	for _, p := range []string{"/s.ts", "/sniffed.ts"} {
		_, err := fetchSegment(context.Background(), f, newKeyCache(), hlsSegment{URL: srv.URL + p})
		if err == nil || !strings.Contains(err.Error(), "HTML") {
			t.Fatalf("%s: err = %v, want an HTML-page error", p, err)
		}
	}
	if hits.Load() != 4 {
		t.Errorf("%d requests, want 4 (one retry each)", hits.Load())
	}
	// Manifests are text and stay allowed to be served as text/html.
	if _, _, err := f.text(context.Background(), srv.URL+"/p.m3u8"); err != nil {
		t.Fatalf("manifest fetch: %v", err)
	}
}

// Bug 5: Referer, Origin and User-Agent reach every redirect hop, whatever the
// host (also https -> http). Cookie and Authorization only go to the original
// domain, and come back when a bounce (site -> sso -> site) returns to it;
// net/http drops them for the rest of the chain after the first foreign hop.
func TestRedirectKeepsBrowserHeaders(t *testing.T) {
	type seen struct{ referer, origin, ua, cookie, auth string }
	var mu sync.Mutex
	got := map[string]seen{}
	var plainPort string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		mu.Lock()
		got[host+r.URL.Path] = seen{r.Referer(), r.Header.Get("Origin"), r.UserAgent(), r.Header.Get("Cookie"), r.Header.Get("Authorization")}
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "http://sso.test:"+plainPort+"/bounce", http.StatusFound)
		case "/bounce":
			http.Redirect(w, r, "http://cdn.site.test:"+plainPort+"/final", http.StatusFound)
		default:
			_, _ = fmt.Fprint(w, "#EXTM3U\n")
		}
	}))
	defer plain.Close()
	plainPort = portOf(plain)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://cdn.site.test:"+plainPort+"/insecure", http.StatusFound)
	}))
	defer secure.Close()

	h := core.Headers{Referer: "https://site.test/watch/1", Origin: "https://site.test", UserAgent: "hydra-test/1",
		Cookie: "sid=abc", Authorization: "Bearer t"}
	f, err := newFetcher(h, 0, time.Millisecond, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	mapTestHosts(f)
	f.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test server

	for _, u := range []string{
		"http://cdn.site.test:" + plainPort + "/start",
		"https://cdn.site.test:" + portOf(secure) + "/m.m3u8",
	} {
		if _, _, err := f.text(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, k := range []string{"cdn.site.test/start", "sso.test/bounce", "cdn.site.test/final", "cdn.site.test/insecure"} {
		s, ok := got[k]
		if !ok {
			t.Fatalf("no request for %s", k)
		}
		if s.referer != h.Referer || s.origin != h.Origin || s.ua != h.UserAgent {
			t.Errorf("%s lost browser headers: %+v", k, s)
		}
		wantCreds := k != "sso.test/bounce"
		if hasCreds := s.cookie == "sid=abc" && s.auth == "Bearer t"; hasCreds != wantCreds {
			t.Errorf("%s: cookie=%q auth=%q, want credentials=%v", k, s.cookie, s.auth, wantCreds)
		}
		if k == "sso.test/bounce" && (s.cookie != "" || s.auth != "") {
			t.Errorf("credentials leaked to another domain: %+v", s)
		}
	}
}

// Bug 3: a stalled segment must not let every later one pile up in memory.
func TestOrderedWriterWindowIsBounded(t *testing.T) {
	const n, conc = 40, 2
	release := make(chan struct{})
	var started atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		if r.URL.Path == "/s0.ts" {
			select { // stall the first segment while the rest are fast
			case <-release:
			case <-time.After(5 * time.Second):
			}
		}
		_, _ = fmt.Fprintf(w, "[%s]", r.URL.Path)
	}))
	defer srv.Close()

	segs := make([]hlsSegment, n)
	var want strings.Builder
	for i := range segs {
		segs[i] = hlsSegment{URL: fmt.Sprintf("%s/s%d.ts", srv.URL, i)}
		fmt.Fprintf(&want, "[/s%d.ts]", i)
	}
	j := testJob(t, Spec{SegmentConcurrency: conc})
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(release)
	}()
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	if err := downloadSegments(j, testFetcher(t, 0), segs, newKeyCache(), out, nil); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out.Name())
	if string(data) != want.String() {
		t.Fatalf("output out of order: %.80s", data)
	}
	if mp := j.maxPending.Load(); mp > 2*conc {
		t.Fatalf("buffered %d segments, window is %d", mp, 2*conc)
	}
	if j.segsDone.Load() != n {
		t.Fatalf("segsDone %d", j.segsDone.Load())
	}
}

// Run must surface a non-retryable HTTP status as *HTTPError, and leave
// nothing behind in the output folder.

// Bug 2, direct downloads: a stream that breaks mid-body resumes with a Range
// request from where it stopped instead of failing the job.
func TestDirectDownloadResumesAfterCut(t *testing.T) {
	body := bytes.Repeat([]byte("abcdefghij"), 20000)
	var hits atomic.Int32
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			mu.Unlock()
		}
		if r.Method == http.MethodGet && r.Header.Get("Range") == "" && hits.Add(1) == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Set("Accept-Ranges", "bytes")
			_, _ = w.Write(body[:len(body)/3])
			w.(http.Flusher).Flush()
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		http.ServeContent(w, r, "clip.bin", time.Time{}, bytes.NewReader(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	res, err := NewJob("d", Spec{Kind: core.KindDirect, URL: srv.URL + "/clip.bin", OutputDir: dir, Filename: "clip",
		Ext: "bin", RetryBackoff: time.Millisecond}, nil).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(res.Path)
	if !bytes.Equal(got, body) || res.Size != int64(len(body)) {
		t.Fatalf("got %d bytes, want %d", len(got), len(body))
	}
	mu.Lock()
	defer mu.Unlock()
	if want := fmt.Sprintf("bytes=%d-", len(body)/3); len(ranges) < 2 || ranges[len(ranges)-1] != want {
		t.Fatalf("requests %q, want a resume with %s", ranges, want)
	}
}

// Bug 1, DASH: BaseURL and template URLs resolve against the redirected MPD.
func TestMPDResolvesAgainstRedirectedURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/watch/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/edge/tok9/manifest.mpd", http.StatusFound)
	})
	mux.HandleFunc("/edge/tok9/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `<MPD mediaPresentationDuration="PT2S"><BaseURL>media/</BaseURL><Period>
<AdaptationSet mimeType="video/mp4"><SegmentTemplate duration="1" initialization="init-$RepresentationID$.mp4" media="$RepresentationID$-$Number$.m4s"/>
<Representation id="v" bandwidth="1" width="2" height="2"/></AdaptationSet></Period></MPD>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	j := testJob(t, Spec{})
	doc, base, err := loadMPD(j, testFetcher(t, 0), srv.URL+"/watch/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	p, d, _ := pickPeriod(doc, "")
	tr, err := findRepresentation(doc, base, p, d, "", "video", qualityPrefs{})
	if err != nil {
		t.Fatal(err)
	}
	if want := srv.URL + "/edge/tok9/media/v-1.m4s"; tr.Segments[0].URL != want {
		t.Errorf("segment = %s, want %s", tr.Segments[0].URL, want)
	}
	if want := srv.URL + "/edge/tok9/media/init-v.mp4"; tr.Init.URL != want {
		t.Errorf("init = %s, want %s", tr.Init.URL, want)
	}
}

// The ranged (parallel) direct downloader resumes a part that breaks
// mid-body from where it stopped, within that part's range.
func TestRangedDownloadResumesPart(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 12500) // 200000 bytes
	const parts = 4
	chunk := len(body) / parts
	cutRange := fmt.Sprintf("bytes=%d-%d", chunk, 2*chunk-1)
	var cut atomic.Bool
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		seen = append(seen, rng)
		mu.Unlock()
		if rng == cutRange && cut.CompareAndSwap(false, true) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", chunk, 2*chunk-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(chunk))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body[chunk : chunk+chunk/2])
			w.(http.Flusher).Flush()
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(body))
	}))
	defer srv.Close()

	j := testJob(t, Spec{})
	f := testFetcher(t, 2)
	var counted atomic.Int64
	f.onBytes = func(n int) { counted.Add(int64(n)) }
	dest := filepath.Join(t.TempDir(), "f.part")
	if err := downloadRanged(j, f, srv.URL+"/f.bin", dest, int64(len(body)), parts); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, body) {
		t.Fatal("ranged download corrupted the file")
	}
	if counted.Load() != int64(len(body)) {
		t.Errorf("progress counted %d, want %d", counted.Load(), len(body))
	}
	mu.Lock()
	defer mu.Unlock()
	resume := fmt.Sprintf("bytes=%d-%d", chunk+chunk/2, 2*chunk-1)
	found := false
	for _, s := range seen {
		found = found || s == resume
	}
	if !found {
		t.Fatalf("no resume request %s in %v", resume, seen)
	}
}
