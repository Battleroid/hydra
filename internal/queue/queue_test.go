package queue

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/web"
)

var errExpired = errors.New("http 403")
var errPermanent = errors.New("drm")

type fakeDL struct {
	run    func(ctx context.Context) (DownloadResult, error)
	paused atomic.Bool
}

func (f *fakeDL) Run(ctx context.Context) (DownloadResult, error) { return f.run(ctx) }
func (f *fakeDL) Pause()                                          { f.paused.Store(true) }
func (f *fakeDL) Resume()                                         { f.paused.Store(false) }

type harness struct {
	m        *Manager
	s        *store.Store
	resolves atomic.Int32
	mu       sync.Mutex
	dl       func(id string, in DownloadInput, sink Sink) Download
}

func newHarness(t *testing.T, mut func(*Options)) *harness {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{s: s}
	o := Options{
		Store: s,
		Router: func(u *url.URL, title string, vars map[string]string) (*Route, error) {
			return &Route{Rule: "default", Render: func(extra map[string]string) (string, error) {
				return u.Hostname() + "/" + extra["job"] + "." + extra["ext"], nil
			}}, nil
		},
		Resolve: func(ctx context.Context, req core.Request, proxy string, q core.Quality, _ func(string, string)) (*core.Resolved, error) {
			h.resolves.Add(1)
			return &core.Resolved{Kind: core.KindDirect, URL: "https://cdn.test/x.webm?sig=1", Ext: "webm", Height: 720, Resolver: "fake"}, nil
		},
		Download: func(id string, in DownloadInput, sink Sink) Download {
			h.mu.Lock()
			f := h.dl
			h.mu.Unlock()
			return f(id, in, sink)
		},
		IsExpired:   func(err error) bool { return errors.Is(err, errExpired) },
		IsPermanent: func(err error) bool { return errors.Is(err, errPermanent) },
		Backoff:     []time.Duration{10 * time.Millisecond},
		Concurrency: 4, PerHost: 2,
	}
	if mut != nil {
		mut(&o)
	}
	h.m = New(o)
	h.dl = func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			sink.Progress(core.Progress{Stage: "downloading", BytesDone: 5, BytesTotal: 10})
			return DownloadResult{RelPath: in.RelPath, Size: 10}, nil
		}}
	}
	t.Cleanup(func() { h.m.Close(); _ = s.Close() })
	return h
}

func (h *harness) setDL(f func(id string, in DownloadInput, sink Sink) Download) {
	h.mu.Lock()
	h.dl = f
	h.mu.Unlock()
}

func waitStatus(t *testing.T, m *Manager, id string, want core.Status) *core.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := m.Get(context.Background(), id)
		if err == nil && j.Status == want {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	j, _ := m.Get(context.Background(), id)
	t.Fatalf("job %s: want %s, have %+v", id, want, j)
	return nil
}

func TestSubmitRunsToDoneWithRenderedPath(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	if err := h.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	events, cancel := h.m.Subscribe()
	defer cancel()
	j, err := h.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/1", Title: "One"})
	if err != nil {
		t.Fatal(err)
	}
	if j.DestPath != "site.test/"+j.ID+".mp4" {
		t.Fatalf("preview path %q", j.DestPath)
	}
	done := waitStatus(t, h.m, j.ID, core.StatusDone)
	if done.DestPath != "site.test/"+j.ID+".webm" || done.Size != 10 || done.Resolved.Height != 720 || done.Attempts != 1 {
		t.Fatalf("done job: %+v", done)
	}
	sawProgress := false
	for !sawProgress {
		select {
		case ev := <-events:
			sawProgress = ev.Type == "progress"
		case <-time.After(time.Second):
			t.Fatal("no progress event")
		}
	}
	logs, _ := h.m.Logs(ctx, j.ID, 50)
	if len(logs) < 3 {
		t.Fatalf("logs: %+v", logs)
	}
	for _, l := range logs {
		if contains(l.Msg, "sig=1") {
			t.Fatalf("signed query leaked into logs: %q", l.Msg)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestExpiredMediaReResolvesWithinAttempt(t *testing.T) {
	h := newHarness(t, nil)
	var calls atomic.Int32
	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			if calls.Add(1) == 1 {
				return DownloadResult{}, errExpired
			}
			return DownloadResult{RelPath: in.RelPath, Size: 1}, nil
		}}
	})
	_ = h.m.Start(context.Background())
	j, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://a.test/p"})
	done := waitStatus(t, h.m, j.ID, core.StatusDone)
	if done.Attempts != 1 || h.resolves.Load() != 2 {
		t.Fatalf("attempts=%d resolves=%d", done.Attempts, h.resolves.Load())
	}
}

func TestRetriesThenFailsAndPermanentStopsEarly(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.MaxAttempts = 3 })
	fail := errors.New("network down")
	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) { return DownloadResult{}, fail }}
	})
	_ = h.m.Start(context.Background())
	j, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://a.test/p"})
	failed := waitStatus(t, h.m, j.ID, core.StatusFailed)
	if failed.Attempts != 3 || failed.Error != "network down" {
		t.Fatalf("failed: %+v", failed)
	}
	as, _ := h.m.Attempts(context.Background(), j.ID)
	if len(as) != 3 || as[2].Error == "" || as[2].Resolver != "fake" {
		t.Fatalf("attempts: %+v", as)
	}

	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) { return DownloadResult{}, errPermanent }}
	})
	j2, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://b.test/p"})
	f2 := waitStatus(t, h.m, j2.ID, core.StatusFailed)
	if f2.Attempts != 1 {
		t.Fatalf("permanent error retried: %d", f2.Attempts)
	}

	// Retry re-queues and succeeds.
	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) { return DownloadResult{RelPath: in.RelPath}, nil }}
	})
	if err := h.m.Retry(context.Background(), j2.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, j2.ID, core.StatusDone)
}

// blockingDL holds every download until released, counting concurrency.
func blockingDL(h *harness, release chan struct{}, cur, peak *atomic.Int32) {
	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			n := cur.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			defer cur.Add(-1)
			select {
			case <-release:
				return DownloadResult{RelPath: in.RelPath}, nil
			case <-ctx.Done():
				return DownloadResult{}, ctx.Err()
			}
		}}
	})
}

func TestPerHostLimitAndCancel(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.PerHost = 1; o.Concurrency = 3 })
	release := make(chan struct{})
	var cur, peak atomic.Int32
	blockingDL(h, release, &cur, &peak)
	_ = h.m.Start(context.Background())
	var ids []string
	for range 3 {
		j, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://same.test/v"})
		ids = append(ids, j.ID)
	}
	other, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://other.test/v"})
	waitStatus(t, h.m, ids[0], core.StatusDownloading)
	waitStatus(t, h.m, other.ID, core.StatusDownloading)
	if j, _ := h.m.Get(context.Background(), ids[1]); j.Status != core.StatusQueued {
		t.Fatalf("second same-host job should wait, is %s", j.Status)
	}
	if err := h.m.Cancel(context.Background(), ids[0]); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, ids[0], core.StatusCanceled)
	waitStatus(t, h.m, ids[1], core.StatusDownloading)
	// Cancelling a queued job needs no worker.
	if err := h.m.Cancel(context.Background(), ids[2]); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, ids[2], core.StatusCanceled)
	close(release)
	waitStatus(t, h.m, ids[1], core.StatusDone)
	waitStatus(t, h.m, other.ID, core.StatusDone)
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency %d", peak.Load())
	}
}

func TestPauseResumeHeldDownload(t *testing.T) {
	h := newHarness(t, nil)
	release := make(chan struct{})
	var cur atomic.Int32
	var last *fakeDL
	var lmu sync.Mutex
	h.setDL(func(id string, in DownloadInput, sink Sink) Download {
		f := &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			cur.Add(1)
			<-release
			return DownloadResult{RelPath: in.RelPath}, nil
		}}
		lmu.Lock()
		last = f
		lmu.Unlock()
		return f
	})
	_ = h.m.Start(context.Background())
	j, _ := h.m.Submit(context.Background(), core.Request{PageURL: "https://a.test/p"})
	waitStatus(t, h.m, j.ID, core.StatusDownloading)
	if err := h.m.Pause(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, j.ID, core.StatusPaused)
	lmu.Lock()
	if !last.paused.Load() {
		t.Fatal("download not paused")
	}
	lmu.Unlock()
	if err := h.m.Resume(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, j.ID, core.StatusDownloading)
	lmu.Lock()
	if last.paused.Load() {
		t.Fatal("download not resumed")
	}
	lmu.Unlock()
	close(release)
	waitStatus(t, h.m, j.ID, core.StatusDone)
}

func TestStartRecoversInterruptedJobs(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, st := range []core.Status{core.StatusDownloading, core.StatusPaused, core.StatusDone} {
		_ = h.s.PutJob(ctx, &core.Job{ID: string(st), Status: st, Host: "a.test",
			Request: core.Request{PageURL: "https://a.test/" + string(st)}, CreatedAt: now, UpdatedAt: now})
	}
	if err := h.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, "downloading", core.StatusDone)
	time.Sleep(50 * time.Millisecond)
	if j, _ := h.m.Get(ctx, "paused"); j.Status != core.StatusPaused {
		t.Fatalf("paused job changed: %s", j.Status)
	}
}

func TestSubmitValidationAndStatsAndDelete(t *testing.T) {
	var removed []string
	h := newHarness(t, func(o *Options) { o.RemoveFile = func(rel string) error { removed = append(removed, rel); return nil } })
	ctx := context.Background()
	for _, bad := range []string{"", "ftp://x/y", "/relative", "https://"} {
		if _, err := h.m.Submit(ctx, core.Request{PageURL: bad}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
	if _, err := h.m.Submit(ctx, core.Request{PageURL: "https://a.test/", Media: []core.MediaHint{{URL: "javascript:alert(1)"}}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("bad hint accepted")
	}
	_ = h.m.Start(ctx)
	j, _ := h.m.Submit(ctx, core.Request{PageURL: "https://a.test/v"})
	waitStatus(t, h.m, j.ID, core.StatusDone)
	st, err := h.m.Stats(ctx)
	if err != nil || st.Done != 1 || st.BytesToday != 10 {
		t.Fatalf("stats %+v %v", st, err)
	}
	if err := h.m.SetHidden(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	if list, total, _ := h.m.List(ctx, web.JobFilter{}); total != 0 || len(list) != 0 {
		t.Fatal("hidden job listed")
	}
	if err := h.m.Delete(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "a.test/"+j.ID+".webm" {
		t.Fatalf("removed %v", removed)
	}
	if _, err := h.m.Get(ctx, j.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("job not deleted")
	}
}

func TestBrokerResyncOnOverflow(t *testing.T) {
	b := newBroker()
	ch, cancel := b.subscribe()
	defer cancel()
	for range subBuffer + 10 {
		b.publish(core.Event{Type: "progress"})
	}
	for range subBuffer {
		<-ch
	}
	b.publish(core.Event{Type: "job"})
	if ev := <-ch; ev.Type != "resync" {
		t.Fatalf("want resync, got %s", ev.Type)
	}
}
