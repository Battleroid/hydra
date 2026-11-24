package proxypool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/proxypool/proxytest"
)

func TestChooserMixAddsADirectSlot(t *testing.T) {
	p := healthyPool(t, 2, Options{PerProxy: 2})
	leases, err := p.Lease(context.Background(), 2, "site.test")
	if err != nil {
		t.Fatal(err)
	}
	c := p.NewChooser(leases, "site.test", ChooserOptions{Mix: true})
	defer c.Close()
	if c.Width() != 6 {
		t.Fatalf("width %d, want (2 proxies + direct) x 2", c.Width())
	}
	ctx := context.Background()
	direct := 0
	var reports []func(bool, int64, int)
	for i := range 6 {
		u, rep, err := c.Pick(ctx, i, 0)
		if err != nil {
			t.Fatal(err)
		}
		if u == "" {
			direct++
		}
		reports = append(reports, rep)
	}
	if direct != 2 {
		t.Fatalf("direct slot took %d of the first 6 picks, want its 2", direct)
	}
	for _, r := range reports {
		r(false, 0, 0)
	}
	// Failures retire the proxies (3 in a row each) but never the direct
	// slot, so Pick keeps working with only the direct connection left.
	for i := range 12 {
		_, rep, err := c.Pick(ctx, 10+i, 0)
		if err != nil {
			t.Fatalf("pick %d: %v", i, err)
		}
		rep(false, 0, 0)
	}
	if got := c.Addrs(); len(got) != 0 {
		t.Fatalf("proxies still in use: %v", got)
	}
	if u, rep, err := c.Pick(ctx, 100, 0); err != nil || u != "" {
		t.Fatalf("pick %q %v, want the direct slot", u, err)
	} else {
		rep(true, 10, 200)
	}
	if c.DirectShare() == 0 {
		t.Fatal("no direct share counted")
	}
}

func TestSetLivePausesChecksAndChangesKnobs(t *testing.T) {
	srv, tlsConf := checkTarget(t)
	px := proxytest.NewHTTP(t)
	p, err := New(context.Background(), Options{CheckURL: srv.URL + "/generate_204", TLS: tlsConf, Tick: 10 * time.Millisecond, Max: 3})
	if err != nil {
		t.Fatal(err)
	}
	p.SetLive(Live{Enabled: false})
	if _, err := p.AddText(px.URL()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Close()
	time.Sleep(150 * time.Millisecond)
	if s := p.Stats(); s.Unchecked != 1 || px.Conns() != 0 {
		t.Fatalf("checked while paused: %+v, %d conns", s, px.Conns())
	}
	p.SetLive(Live{Enabled: true, PerProxy: 5, Max: 2})
	waitFor(t, "a check after switching on", func() bool { return p.Stats().Healthy == 1 })
	if l := p.LiveSettings(); l.PerProxy != 5 || l.Max != 2 || l.CheckInterval != 10*time.Minute {
		t.Fatalf("live %+v", l)
	}
	leases, err := p.Lease(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if c := p.NewChooser(leases, "", ChooserOptions{}); c.Width() != 5 {
		t.Fatalf("width %d with 5 per proxy", c.Width())
	} else {
		c.Close()
	}
	res, _ := p.AddText(strings.Join([]string{"http://10.1.0.1:80", "http://10.1.0.2:80"}, "\n"))
	if res.Added != 1 || res.Skipped != 1 {
		t.Fatalf("add under a cap of 2: %+v", res)
	}
}
