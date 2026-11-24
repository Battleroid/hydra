package media

import (
	"context"
	"testing"
	"time"
)

func TestGlobalBandwidthLimitIsLive(t *testing.T) {
	t.Cleanup(func() { SetBandwidthLimit(0) })
	ctx := context.Background()
	if err := global.wait(ctx, 10<<20); err != nil { // off: no wait at all
		t.Fatal(err)
	}
	SetBandwidthLimit(256) // KiB/s, burst 64 KiB
	if BandwidthLimit() != 256 {
		t.Fatalf("limit %d", BandwidthLimit())
	}
	start := time.Now()
	for range 4 {
		if err := global.wait(ctx, 32<<10); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("128 KiB at 256 KiB/s took %s", d)
	}
	// A read larger than the bucket still gets through (in bucketfuls).
	SetBandwidthLimit(64)
	big := make(chan error, 1)
	go func() { big <- global.wait(ctx, 128<<10) }()
	select {
	case err := <-big:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a 128 KiB read never fits a 64 KiB/s cap")
	}
	// A reader waiting on a slow cap is let go when the cap is lifted.
	SetBandwidthLimit(1)
	done := make(chan struct{})
	go func() { _ = global.wait(ctx, 256<<10); close(done) }()
	time.Sleep(50 * time.Millisecond)
	SetBandwidthLimit(0)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not released when the cap was lifted")
	}
}
