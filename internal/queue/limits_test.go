package queue

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// gate is a downloader whose jobs run until released, counting how many run.
type gate struct {
	running, peak, started atomic.Int32
	release                chan struct{}
}

func newGate(h *harness) *gate {
	g := &gate{release: make(chan struct{})}
	h.mu.Lock()
	h.dl = func(id string, in DownloadInput, sink Sink) Download {
		return &fakeDL{run: func(ctx context.Context) (DownloadResult, error) {
			g.started.Add(1)
			n := g.running.Add(1)
			for {
				p := g.peak.Load()
				if n <= p || g.peak.CompareAndSwap(p, n) {
					break
				}
			}
			defer g.running.Add(-1)
			select {
			case <-g.release:
			case <-ctx.Done():
				return DownloadResult{}, ctx.Err()
			}
			return DownloadResult{RelPath: in.RelPath, Size: 1}, nil
		}}
	}
	h.mu.Unlock()
	return g
}

// one lets one job finish.
func (g *gate) one() { g.release <- struct{}{} }

func waitFor(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func submitN(t *testing.T, h *harness, n int) []string {
	t.Helper()
	var ids []string
	for range n {
		j, err := h.m.Submit(context.Background(), core.Request{PageURL: "https://one.test/v"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	return ids
}

func TestSetLimitsRaiseStartsWaitingJobsAtOnce(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Concurrency, o.PerHost = 8, 1 })
	g := newGate(h)
	if err := h.m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	submitN(t, h, 5)
	waitFor(t, "one job", 2*time.Second, func() bool { return g.running.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := g.running.Load(); n != 1 {
		t.Fatalf("%d running under a per-host limit of 1", n)
	}
	// Well inside the scheduler's 5 s tick: SetLimits itself must wake it.
	h.m.SetLimits(0, 3)
	waitFor(t, "three jobs", time.Second, func() bool { return g.running.Load() == 3 })
	time.Sleep(50 * time.Millisecond)
	if n := g.running.Load(); n != 3 {
		t.Fatalf("%d running, want 3", n)
	}
	st, _ := h.m.Stats(context.Background())
	if st.Running != 3 || st.Slots != 8 || st.PerHost != 3 {
		t.Fatalf("stats %+v", st)
	}
	for range 5 {
		g.one()
	}
}

func TestSetLimitsLowerKillsNothingAndHoldsNewJobs(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Concurrency, o.PerHost = 8, 3 })
	g := newGate(h)
	if err := h.m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ids := submitN(t, h, 5)
	waitFor(t, "three jobs", 2*time.Second, func() bool { return g.running.Load() == 3 })
	h.m.SetLimits(0, 1)
	time.Sleep(100 * time.Millisecond)
	if n, s := g.running.Load(), g.started.Load(); n != 3 || s != 3 {
		t.Fatalf("after lowering: %d running, %d started; want the 3 to keep running and none to start", n, s)
	}
	for _, id := range ids {
		j, _ := h.m.Get(context.Background(), id)
		if j.Status == core.StatusCanceled || j.Status == core.StatusFailed {
			t.Fatalf("job %s ended %s after the limit was lowered", id, j.Status)
		}
	}
	// Two finish: 1 running is not below the limit of 1, so nothing starts.
	g.one()
	g.one()
	waitFor(t, "one left", time.Second, func() bool { return g.running.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if s := g.started.Load(); s != 3 {
		t.Fatalf("%d started while the count was at the limit", s)
	}
	// The third finishes: now one new job may start, and only one.
	g.one()
	waitFor(t, "a new job", time.Second, func() bool { return g.started.Load() == 4 })
	time.Sleep(100 * time.Millisecond)
	if n, s := g.running.Load(), g.started.Load(); n != 1 || s != 4 {
		t.Fatalf("%d running, %d started; want 1 and 4", n, s)
	}
	if p := g.peak.Load(); p != 3 {
		t.Fatalf("peak %d", p)
	}
	g.one()
	g.one()
}
