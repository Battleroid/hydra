package media

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// recSink records everything a job reports.
type recSink struct {
	mu       sync.Mutex
	progress []core.Progress
	logs     []string
}

func (s *recSink) Progress(p core.Progress) {
	s.mu.Lock()
	s.progress = append(s.progress, p)
	s.mu.Unlock()
}

func (s *recSink) Log(level, msg string) {
	s.mu.Lock()
	s.logs = append(s.logs, level+": "+msg)
	s.mu.Unlock()
}

func (s *recSink) last() core.Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.progress) == 0 {
		return core.Progress{}
	}
	return s.progress[len(s.progress)-1]
}

// testJob returns a job wired for calling internal helpers directly.
func testJob(t *testing.T, spec Spec) *Job {
	t.Helper()
	if spec.RetryBackoff == 0 {
		spec.RetryBackoff = time.Millisecond
	}
	j := NewJob("t", spec, &recSink{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	j.ctx = ctx
	return j
}

func testFetcher(t *testing.T, retries int) *fetcher {
	t.Helper()
	f, err := newFetcher(core.Headers{}, retries, time.Millisecond, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// mapTestHosts makes every "*.test" hostname dial 127.0.0.1 on the same port,
// so tests can use distinct host names against local listeners.
func mapTestHosts(f *fetcher) {
	tr := f.client.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		if strings.HasSuffix(host, ".test") {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return directDialer.DialContext(ctx, network, addr)
	}
}

func portOf(srv *httptest.Server) string {
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return port
}

// listDir returns the names in dir (recursively), for leftover checks.
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && p != dir {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	return out
}

func mustContain(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}
