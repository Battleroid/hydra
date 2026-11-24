package media

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Bug 1: relative URIs resolve against the URL the playlist was finally
// served from, not the one requested.
// cutOnce serves body, except that the first request for it sends half and
// then drops the connection.
// Bug 2: a body that breaks mid-read is retried, and the bytes from the
// broken attempt are taken back out of the progress count.
// Bug 2: a 200 HTML page in place of a segment is an error, not media.
// Bug 5: Referer, Origin and User-Agent reach every redirect hop, whatever the
// host (also https -> http). Cookie and Authorization only go to the original
// domain, and come back when a bounce (site -> sso -> site) returns to it;
// net/http drops them for the rest of the chain after the first foreign hop.
// Bug 3: a stalled segment must not let every later one pile up in memory.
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
