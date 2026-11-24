package main

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/media"
	"github.com/Battleroid/hls-hydra/internal/proxypool"
	"github.com/Battleroid/hls-hydra/internal/queue"
	"github.com/Battleroid/hls-hydra/internal/settings"
	"github.com/Battleroid/hls-hydra/internal/store"
)

type blockingDL struct {
	running *atomic.Int32
	release chan struct{}
	rel     string
}

func (d *blockingDL) Run(ctx context.Context) (queue.DownloadResult, error) {
	d.running.Add(1)
	defer d.running.Add(-1)
	select {
	case <-d.release:
	case <-ctx.Done():
		return queue.DownloadResult{}, ctx.Err()
	}
	return queue.DownloadResult{RelPath: d.rel, Size: 1}, nil
}
func (*blockingDL) Pause()  {}
func (*blockingDL) Resume() {}

// The live path as serve() wires it: settings.Manager.Get in the adapters
// and applySettings as the subscriber. A save changes the running queue and
// the next job's pool decision, with no restart.
func TestSettingsApplyLive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "hydra.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	set, err := settings.New(ctx, settings.Options{Store: st, Pool: true, Getenv: func(k string) string {
		return map[string]string{"HYDRA_PER_HOST": "1", "HYDRA_POOL_DIRECT": "never"}[k]
	}})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := proxypool.New(ctx, proxypool.Options{LeaseWait: 100 * time.Millisecond}) // empty
	if err != nil {
		t.Fatal(err)
	}
	var running atomic.Int32
	release := make(chan struct{})
	var mu sync.Mutex
	var modes []string
	poolRule := atomic.Bool{}
	q := queue.New(queue.Options{
		Store: st,
		Router: func(u *url.URL, _ string, _ map[string]string) (*queue.Route, error) {
			r := &queue.Route{Rule: "r", Direct: set.Get().PoolDirect, Render: func(extra map[string]string) (string, error) {
				return extra["job"] + ".mp4", nil
			}}
			if poolRule.Load() {
				r.Pool = queue.PoolSpread
			}
			return r, nil
		},
		Resolve: func(context.Context, core.Request, string, core.Quality, func(string, string)) (*core.Resolved, error) {
			return &core.Resolved{Kind: core.KindDirect, URL: "https://cdn.test/x.mp4", Ext: "mp4", Resolver: "fake"}, nil
		},
		Download: func(_ string, in queue.DownloadInput, _ queue.Sink) queue.Download {
			mu.Lock()
			modes = append(modes, in.PoolMode)
			mu.Unlock()
			return &blockingDL{running: &running, release: release, rel: in.RelPath}
		},
		Pool:        poolOpener(pool, set.Get),
		Concurrency: set.Get().Jobs, PerHost: set.Get().PerHost, MaxAttempts: 1,
	})
	set.Subscribe(applySettings(q, pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(q.Close)
	wait := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second) // well inside the queue's 5 s tick
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for range 3 {
		if _, err := q.Submit(ctx, core.Request{PageURL: "https://one.test/v"}); err != nil {
			t.Fatal(err)
		}
	}
	wait("one job under HYDRA_PER_HOST=1", func() bool { return running.Load() == 1 })
	if err := set.Update(ctx, map[string]string{settings.JobsPerHost: "3"}, nil); err != nil {
		t.Fatal(err)
	}
	wait("three jobs after the save", func() bool { return running.Load() == 3 })
	for range 3 {
		release <- struct{}{}
	}
	wait("drained", func() bool { return running.Load() == 0 })

	// A pool rule with an empty pool and direct: never fails while the pool
	// is on; switched off in settings, the next one goes direct.
	poolRule.Store(true)
	j, _ := q.Submit(ctx, core.Request{PageURL: "https://two.test/v"})
	wait("the pooled job fails", func() bool { g, _ := q.Get(ctx, j.ID); return g.Status == core.StatusFailed })
	if err := set.Update(ctx, map[string]string{settings.PoolEnabled: "off", settings.JobsBandwidth: "512"}, nil); err != nil {
		t.Fatal(err)
	}
	if media.BandwidthLimit() != 512 {
		t.Errorf("bandwidth cap %d after the save", media.BandwidthLimit())
	}
	media.SetBandwidthLimit(0)
	if pool.LiveSettings().Enabled {
		t.Error("the pool is still on after the save")
	}
	j2, _ := q.Submit(ctx, core.Request{PageURL: "https://two.test/w"})
	wait("the job runs", func() bool { return running.Load() == 1 })
	release <- struct{}{}
	wait("the job is done", func() bool { g, _ := q.Get(ctx, j2.ID); return g.Status == core.StatusDone })
	mu.Lock()
	defer mu.Unlock()
	if last := modes[len(modes)-1]; last != "" {
		t.Errorf("the job after switching the pool off downloaded in mode %q", last)
	}
}
