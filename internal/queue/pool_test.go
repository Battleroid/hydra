package queue

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
)

var errBound = errors.New("ip-bound")

type fakeSession struct {
	mode, proxy string
	mu          sync.Mutex
	closed      int
	closeErr    error
}

func (s *fakeSession) Proxy() string { return s.proxy }
func (s *fakeSession) Scrub(m string) string {
	return strings.ReplaceAll(m, "s3cret", "…")
}
func (s *fakeSession) Close(err error) {
	s.mu.Lock()
	s.closed++
	s.closeErr = err
	s.mu.Unlock()
}

type poolHarness struct {
	mu       sync.Mutex
	sessions []*fakeSession
	resolved []string // proxy per resolve
	dlProxy  []string
	dlMode   []string
}

func (p *poolHarness) opener(_ context.Context, _, _, mode string, _ func(string, string)) (PoolSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := &fakeSession{mode: mode}
	if mode == PoolSingle {
		s.proxy = "http://u:s3cret@10.0.0." + string(rune('1'+len(p.sessions))) + ":8080"
	}
	p.sessions = append(p.sessions, s)
	return s, nil
}

func poolRoute(mode string) func(*Options) {
	return func(o *Options) {
		o.Router = func(u *url.URL, _ string, _ map[string]string) (*Route, error) {
			return &Route{Rule: "pooled", Pool: mode, Render: func(extra map[string]string) (string, error) {
				return u.Hostname() + "/" + extra["job"] + "." + extra["ext"], nil
			}}, nil
		}
	}
}

func TestSingleSessionCarriesResolveAndDownload(t *testing.T) {
	ph := &poolHarness{}
	h := newHarness(t, func(o *Options) {
		poolRoute(PoolSingle)(o)
		o.Pool = ph.opener
		o.Resolve = func(_ context.Context, _ core.Request, proxy string, _ core.Quality, logf func(string, string)) (*core.Resolved, error) {
			ph.mu.Lock()
			ph.resolved = append(ph.resolved, proxy)
			ph.mu.Unlock()
			logf("info", "fetching page via "+proxy)
			return &core.Resolved{Kind: core.KindDirect, URL: "https://cdn.test/x.mp4", Ext: "mp4", Resolver: "fake"}, nil
		}
	})
	h.setDL(func(_ string, in DownloadInput, sink Sink) Download {
		ph.mu.Lock()
		ph.dlProxy = append(ph.dlProxy, in.Proxy)
		ph.dlMode = append(ph.dlMode, in.PoolMode)
		ph.mu.Unlock()
		return &fakeDL{run: func(context.Context) (DownloadResult, error) {
			sink.Log("info", "segment via "+in.Proxy)
			return DownloadResult{RelPath: in.RelPath, Size: 1}, nil
		}}
	})
	ctx := context.Background()
	_ = h.m.Start(ctx)
	j, _ := h.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/1"})
	waitStatus(t, h.m, j.ID, core.StatusDone)
	ph.mu.Lock()
	defer ph.mu.Unlock()
	if len(ph.sessions) != 1 || ph.sessions[0].closed != 1 || ph.sessions[0].closeErr != nil {
		t.Fatalf("sessions %+v", ph.sessions)
	}
	p := ph.sessions[0].proxy
	if ph.resolved[0] != p || ph.dlProxy[0] != p || ph.dlMode[0] != PoolSingle {
		t.Fatalf("resolve %v download %v mode %v, want %s", ph.resolved, ph.dlProxy, ph.dlMode, p)
	}
	logs, _ := h.m.Logs(ctx, j.ID, 100)
	for _, l := range logs {
		if strings.Contains(l.Msg, "s3cret") {
			t.Fatalf("password in log: %s", l.Msg)
		}
	}
}

func TestSpreadFallsBackToSingleWhenIPBound(t *testing.T) {
	ph := &poolHarness{}
	h := newHarness(t, func(o *Options) {
		poolRoute(PoolSpread)(o)
		o.Pool = ph.opener
		o.IsIPBound = func(err error) bool { return errors.Is(err, errBound) }
		o.Resolve = func(_ context.Context, _ core.Request, proxy string, _ core.Quality, _ func(string, string)) (*core.Resolved, error) {
			ph.mu.Lock()
			ph.resolved = append(ph.resolved, proxy)
			ph.mu.Unlock()
			return &core.Resolved{Kind: core.KindDirect, URL: "https://cdn.test/x.mp4", Ext: "mp4", Resolver: "fake"}, nil
		}
	})
	h.setDL(func(_ string, in DownloadInput, _ Sink) Download {
		ph.mu.Lock()
		ph.dlMode = append(ph.dlMode, in.PoolMode)
		ph.mu.Unlock()
		return &fakeDL{run: func(context.Context) (DownloadResult, error) {
			if in.PoolMode == PoolSpread {
				return DownloadResult{}, errBound
			}
			return DownloadResult{RelPath: in.RelPath, Size: 1}, nil
		}}
	})
	ctx := context.Background()
	_ = h.m.Start(ctx)
	j, _ := h.m.Submit(ctx, core.Request{PageURL: "https://bound.test/v/1"})
	done := waitStatus(t, h.m, j.ID, core.StatusDone)
	if done.Attempts != 1 {
		t.Fatalf("fallback used %d attempts", done.Attempts)
	}
	ph.mu.Lock()
	if strings.Join(ph.dlMode, ",") != "spread,single" || len(ph.sessions) != 2 ||
		ph.sessions[0].closed != 1 || !errors.Is(ph.sessions[0].closeErr, errBound) || ph.sessions[1].closed != 1 {
		t.Fatalf("modes %v sessions %+v", ph.dlMode, ph.sessions)
	}
	if ph.resolved[0] != "" || ph.resolved[1] != ph.sessions[1].proxy {
		t.Fatalf("resolves went through %v", ph.resolved)
	}
	ph.mu.Unlock()
	logs, _ := h.m.Logs(ctx, j.ID, 100)
	var all []string
	for _, l := range logs {
		all = append(all, l.Msg)
	}
	if s := strings.Join(all, "\n"); !strings.Contains(s, "IP-bound") || !strings.Contains(s, "falling back to single") {
		t.Fatalf("logs: %s", s)
	}
	// The host is remembered: the next spread job starts as single.
	j2, _ := h.m.Submit(ctx, core.Request{PageURL: "https://bound.test/v/2"})
	waitStatus(t, h.m, j2.ID, core.StatusDone)
	ph.mu.Lock()
	defer ph.mu.Unlock()
	if last := ph.dlMode[len(ph.dlMode)-1]; last != PoolSingle || len(ph.dlMode) != 3 {
		t.Fatalf("second job modes %v", ph.dlMode)
	}
}

func TestSessionReleasedOnCancelAndRefusedWithoutPool(t *testing.T) {
	ph := &poolHarness{}
	started := make(chan struct{})
	h := newHarness(t, func(o *Options) {
		poolRoute(PoolSpread)(o)
		o.Pool = ph.opener
	})
	h.setDL(func(_ string, _ DownloadInput, _ Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			close(started)
			<-ctx.Done()
			return DownloadResult{}, ctx.Err()
		}}
	})
	ctx := context.Background()
	_ = h.m.Start(ctx)
	j, _ := h.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/1"})
	<-started
	if err := h.m.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h.m, j.ID, core.StatusCanceled)
	ph.mu.Lock()
	if len(ph.sessions) != 1 || ph.sessions[0].closed != 1 {
		t.Fatalf("sessions after cancel %+v", ph.sessions)
	}
	ph.mu.Unlock()

	h2 := newHarness(t, poolRoute(PoolSingle)) // no Options.Pool
	_ = h2.m.Start(ctx)
	j2, _ := h2.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/2"})
	failed := waitStatus(t, h2.m, j2.ID, core.StatusFailed)
	if !strings.Contains(failed.Error, "proxy pool") || !strings.Contains(failed.Error, "has none") {
		t.Fatalf("no-pool job: %+v", failed)
	}
}

func TestDeleteAndCancelDiscardKeptWork(t *testing.T) {
	var mu sync.Mutex
	var discarded []string
	h := newHarness(t, func(o *Options) {
		o.DiscardWork = func(j *core.Job) { mu.Lock(); discarded = append(discarded, j.ID); mu.Unlock() }
		o.MaxAttempts = 1
	})
	h.setDL(func(_ string, _ DownloadInput, _ Sink) Download {
		return &fakeDL{run: func(context.Context) (DownloadResult, error) { return DownloadResult{}, errors.New("network down") }}
	})
	ctx := context.Background()
	_ = h.m.Start(ctx)
	a, _ := h.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/1"})
	b, _ := h.m.Submit(ctx, core.Request{PageURL: "https://site.test/v/2"})
	waitStatus(t, h.m, a.ID, core.StatusFailed)
	waitStatus(t, h.m, b.ID, core.StatusFailed)
	if err := h.m.Cancel(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Delete(ctx, b.ID, false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(discarded, ",") != a.ID+","+b.ID {
		t.Fatalf("discarded %v", discarded)
	}
}
