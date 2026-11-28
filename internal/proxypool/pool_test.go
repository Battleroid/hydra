package proxypool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hydra/internal/proxypool/proxytest"
	"github.com/Battleroid/hydra/internal/store"
)

func TestParseLineFormats(t *testing.T) {
	good := map[string]Entry{
		"1.2.3.4:8080":                    {Host: "1.2.3.4", Port: 8080},
		"  5.6.7.8:3128  US elite proxy":  {Host: "5.6.7.8", Port: 3128},
		"socks5://u:p@5.6.7.8:1080":       {Scheme: "socks5", Host: "5.6.7.8", Port: 1080, User: "u", Pass: "p"},
		"SOCKS5H://9.9.9.9:1080":          {Scheme: "socks5h", Host: "9.9.9.9", Port: 1080},
		"https://proxy.example.net:443":   {Scheme: "https", Host: "proxy.example.net", Port: 443},
		"[2001:4860::8888]:3128":          {Host: "2001:4860::8888", Port: 3128},
		"9.9.9.9:80:alice:s3cret":         {Host: "9.9.9.9", Port: 80, User: "alice", Pass: "s3cret"},
		"bob:pw@8.8.4.4:3128":             {Host: "8.8.4.4", Port: 3128, User: "bob", Pass: "pw"},
		"\xef\xbb\xbf1.1.1.1:8080\r":      {Host: "1.1.1.1", Port: 8080},
		"Proxy.Example.ORG:8000,whatever": {Host: "proxy.example.org", Port: 8000},
	}
	for line, want := range good {
		got, err := ParseLine(line, "")
		if err != nil || got != want {
			t.Errorf("%q: got %+v, %v; want %+v", line, got, err, want)
		}
	}
	if e, _ := ParseLine("1.2.3.4:8080", "socks5"); e.Scheme != "socks5" {
		t.Errorf("default scheme not applied: %+v", e)
	}
	for _, bad := range []string{"nonsense", "1.2.3.4", "1.2.3.4:0", "1.2.3.4:99999", "ftp://1.2.3.4:21",
		"socks4://1.2.3.4:1080", "http://1.2.3.4:80/path", "bad_host!:80", strings.Repeat("a", 600) + ":80"} {
		if _, err := ParseLine(bad, ""); err == nil || errors.Is(err, errSkip) {
			t.Errorf("%q accepted (%v)", bad, err)
		}
	}
	for _, skip := range []string{"", "   ", "# comment", "// note"} {
		if _, err := ParseLine(skip, ""); !errors.Is(err, errSkip) {
			t.Errorf("%q: %v, want skip", skip, err)
		}
	}
}

func TestParseListPublicOnlyDuplicatesAndCap(t *testing.T) {
	text := "8.8.8.8:3128\n8.8.8.8:3128\n10.0.0.1:8080\n127.0.0.1:1080\n192.168.1.5:80\n169.254.1.1:80\n100.64.1.1:80\n" +
		"proxy.example.net:80\njunk line\n# comment\n\n2001:4860::1:80\n[2001:4860::1]:80\n[::1]:80\n1.0.0.1:8080\n"
	res, err := ParseList(strings.NewReader(text), "http", true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range res.Entries {
		got = append(got, e.Addr())
	}
	if strings.Join(got, ",") != "8.8.8.8:3128,[2001:4860::1]:80,1.0.0.1:8080" || res.Invalid != 9 {
		t.Fatalf("entries %v invalid %d", got, res.Invalid)
	}
	// The same text from the user's own file keeps the private ones.
	own, _ := ParseList(strings.NewReader(text), "", false)
	if len(own.Entries) != 10 {
		t.Fatalf("own list: %d entries", len(own.Entries))
	}
	big := strings.Repeat("1.2.3.4:8080\n", MaxListBytes/13+10)
	if _, err := ParseList(strings.NewReader(big), "", true); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("size cap: %v", err)
	}
}

func TestParseSource(t *testing.T) {
	for raw, want := range map[string][2]string{
		"https://lists.test/socks5.txt":            {"https://lists.test/socks5.txt", "socks5"},
		"https://lists.test/proxies/http.txt":      {"https://lists.test/proxies/http.txt", "http"},
		"https://lists.test/all.txt":               {"https://lists.test/all.txt", ""},
		"socks5h=https://lists.test/all.txt":       {"https://lists.test/all.txt", "socks5h"},
		"http=https://lists.test/socks5/mixed.txt": {"https://lists.test/socks5/mixed.txt", "http"},
	} {
		u, s, err := ParseSource(raw)
		if err != nil || u != want[0] || s != want[1] {
			t.Errorf("%s: %s %s %v", raw, u, s, err)
		}
	}
	for _, bad := range []string{"https://lists.test/socks4.txt", "ftp://lists.test/x", "socks4=https://x.test/a", "not a url"} {
		if _, _, err := ParseSource(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

/* --- scoring --------------------------------------------------------- */

func TestCooldownBackoffAndDeath(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	px := &proxy{state: StateHealthy}
	var waits []time.Duration
	for range deadAfter - 1 {
		px.record(now, false, 0, 0, 0, 0, "refused", false)
		waits = append(waits, px.cooldown.Sub(now))
	}
	want := []time.Duration{20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) || px.state != StateCooling || px.lastErr != "refused" {
		t.Fatalf("cooldowns %v state %s", waits, px.state)
	}
	px.record(now, false, 0, 0, 0, 0, "refused", false)
	if px.state != StateDead || px.cooldown.Sub(now) != deadRecheck || !px.deadSince.Equal(now) {
		t.Fatalf("after %d failures: %s, cooldown %s", deadAfter, px.state, px.cooldown.Sub(now))
	}
	later := now.Add(time.Hour)
	px.record(later, false, 0, 0, 0, 0, "still", false)
	if !px.deadSince.Equal(now) {
		t.Fatal("deadSince moved on a further failure")
	}
	// A site's own error says nothing about the proxy; neither does a cancel.
	before := *px
	px.record(later, false, 0, 0, 0, 404, "not found", false)
	px.record(later, false, 0, 0, 0, StatusCanceled, "", false)
	if px.fail != before.fail || px.consec != before.consec {
		t.Fatal("404 or cancel counted against the proxy")
	}
	px.record(later, true, 1<<20, time.Second, 0, 200, "", false)
	if px.state != StateHealthy || px.consec != 0 || !px.cooldown.IsZero() || px.bps != 1<<20 || !px.deadSince.IsZero() {
		t.Fatalf("after success: %+v", px)
	}
	rl := &proxy{}
	rl.record(now, false, 0, 0, 0, http.StatusTooManyRequests, "slow down", false)
	if rl.cooldown.Sub(now) != cooldown429 {
		t.Fatalf("429 cooldown %s", rl.cooldown.Sub(now))
	}
}

func TestScoreOrderAndDecay(t *testing.T) {
	now := time.Now()
	mk := func(ok, bad int, lat time.Duration, bps float64) *proxy {
		px := &proxy{}
		for range ok {
			px.record(now, true, 0, 0, lat, 200, "", false)
		}
		for range bad {
			px.record(now, false, 0, 0, 0, 0, "x", false)
		}
		px.bps = bps
		return px
	}
	reliable := mk(20, 0, 100*time.Millisecond, 0)
	flaky := mk(10, 10, 100*time.Millisecond, 0)
	fresh := &proxy{}
	slow := mk(20, 0, 3*time.Second, 0)
	fast := mk(20, 0, 100*time.Millisecond, 2<<20)
	if !(fast.score() > reliable.score() && reliable.score() > slow.score() && reliable.score() > flaky.score() && reliable.score() > fresh.score()) {
		t.Fatalf("scores: fast %.3f reliable %.3f slow %.3f flaky %.3f fresh %.3f",
			fast.score(), reliable.score(), slow.score(), flaky.score(), fresh.score())
	}
	// Counts halve every halfLife.
	px := mk(8, 4, 0, 0)
	px.decay(now.Add(halfLife))
	if px.succ < 3.99 || px.succ > 4.01 || px.fail < 1.99 || px.fail > 2.01 {
		t.Fatalf("decay: succ %.2f fail %.2f", px.succ, px.fail)
	}
}

/* --- leasing ---------------------------------------------------------- */

// healthyPool returns a pool holding n healthy proxies that are never
// dialed (the scheduler is not started).
func healthyPool(t *testing.T, n int, o Options) *Pool {
	t.Helper()
	p, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "http://10.9.0.%d:8080\n", i+1)
	}
	if _, err := p.AddText(b.String()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	for _, px := range p.proxies {
		px.record(p.o.Now(), true, 0, 0, 50*time.Millisecond, 200, "", false)
	}
	p.mu.Unlock()
	return p
}

func TestLeaseDistinctExclusiveAndWait(t *testing.T) {
	p := healthyPool(t, 6, Options{LeaseWait: 300 * time.Millisecond, PerProxy: 2})
	ctx := context.Background()
	a, err := p.Lease(ctx, 4, "site.test")
	if err != nil || len(a) != 4 {
		t.Fatalf("lease 4: %d %v", len(a), err)
	}
	seen := map[string]bool{}
	for _, l := range a {
		if seen[l.Addr()] {
			t.Fatalf("lease handed out %s twice", l.Addr())
		}
		seen[l.Addr()] = true
	}
	b, err := p.Lease(ctx, 4, "site.test")
	if err != nil || len(b) != 2 {
		t.Fatalf("second lease: %d %v (want the 2 left)", len(b), err)
	}
	for _, l := range b {
		if seen[l.Addr()] {
			t.Fatalf("%s leased to two jobs", l.Addr())
		}
	}
	if st := p.Stats(); st.InUse != 6 || st.Healthy != 6 {
		t.Fatalf("stats %+v", st)
	}
	// Nothing free: a third job waits, and gets the proxy released meanwhile.
	go func() { time.Sleep(50 * time.Millisecond); a[0].Release(); a[0].Release() }()
	c, err := p.Lease(ctx, 1, "other.test")
	if err != nil || len(c) != 1 || c[0].Addr() != a[0].Addr() {
		t.Fatalf("waiting lease: %v %v", c, err)
	}
	// ...and gives up after LeaseWait.
	start := time.Now()
	if _, err := p.Lease(ctx, 1, ""); !errors.Is(err, ErrNoProxies) || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("exhausted: %v after %s", err, time.Since(start))
	}
	empty, _ := New(ctx, Options{})
	if _, err := empty.Lease(ctx, 1, ""); !errors.Is(err, ErrNoProxies) {
		t.Fatalf("empty pool: %v", err)
	}
}

func TestChooserPerProxyCapRetryAndRetire(t *testing.T) {
	p := healthyPool(t, 5, Options{PerProxy: 2})
	leases, err := p.Lease(context.Background(), 3, "site.test")
	if err != nil || len(leases) != 3 {
		t.Fatal(len(leases), err)
	}
	var logs []string
	var lmu sync.Mutex
	c := p.NewChooser(leases, "site.test", ChooserOptions{Logf: func(_, msg string) { lmu.Lock(); logs = append(logs, msg); lmu.Unlock() }})
	defer c.Close()
	if c.Width() != 6 {
		t.Fatalf("width %d", c.Width())
	}
	ctx := context.Background()
	per := map[string]int{}
	var reports []func(bool, int64, int)
	for i := range 6 {
		u, rep, err := c.Pick(ctx, i, 0)
		if err != nil {
			t.Fatal(err)
		}
		per[u]++
		reports = append(reports, rep)
	}
	for u, n := range per {
		if n != 2 {
			t.Fatalf("%s got %d pieces (cap 2): %v", u, n, per)
		}
	}
	// Every slot is busy: the next Pick blocks until a report frees one.
	got := make(chan string, 1)
	go func() {
		u, rep, _ := c.Pick(ctx, 99, 0)
		rep(true, 0, 200)
		got <- u
	}()
	select {
	case <-got:
		t.Fatal("Pick did not wait for a free slot")
	case <-time.After(50 * time.Millisecond):
	}
	reports[0](true, 1<<20, 200)
	if u := <-got; u == "" {
		t.Fatal("no proxy after a slot freed")
	}
	for _, r := range reports[1:] {
		r(true, 0, 200)
	}
	// A retry lands on a different proxy than the try before.
	u0, r0, _ := c.Pick(ctx, 7, 0)
	r0(false, 0, 0)
	u1, r1, _ := c.Pick(ctx, 7, 1)
	r1(true, 0, 200)
	if u0 == u1 {
		t.Fatalf("retry reused %s", u0)
	}
	// Three failures in a row retire a proxy; the chooser tops up from the pool.
	bad := u1
	for i := range retireAfter {
		var held []func(bool, int64, int) // keep the others busy until bad comes up
		for {
			u, rep, err := c.Pick(ctx, 100+i, 0)
			if err != nil {
				t.Fatal(err)
			}
			if u == bad {
				rep(false, 0, 0)
				break
			}
			held = append(held, rep)
		}
		for _, r := range held {
			r(true, 0, 200)
		}
	}
	addrs := strings.Join(c.Addrs(), ",")
	if strings.Contains(addrs, strings.TrimPrefix(bad, "http://")) {
		t.Fatalf("retired proxy still in use: %s", addrs)
	}
	c.lastTop = time.Time{}
	if _, rep, err := c.Pick(ctx, 200, 0); err != nil {
		t.Fatal(err)
	} else {
		rep(true, 0, 200)
	}
	if n := len(c.Addrs()); n != 3 {
		t.Fatalf("after top-up %d proxies, want 3 (%v)", n, c.Addrs())
	}
	lmu.Lock()
	joined := strings.Join(logs, "\n")
	lmu.Unlock()
	if !strings.Contains(joined, "stops using it") || !strings.Contains(joined, "added") {
		t.Fatalf("logs: %s", joined)
	}
	c.Close()
	if st := p.Stats(); st.InUse != 0 {
		t.Fatalf("leases left after Close: %+v", st)
	}
}

/* --- health checks ---------------------------------------------------- */

func checkTarget(t *testing.T) (*httptest.Server, *tls.Config) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/generate_204" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	return srv, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHealthCheckThroughFakeProxies(t *testing.T) {
	srv, tlsConf := checkTarget(t)
	httpP := proxytest.NewHTTP(t)
	socksP := proxytest.NewSOCKS5(t, proxytest.WithAuth("u", "pw"))
	bareSocks := proxytest.NewSOCKS5(t)
	bareHTTP := proxytest.NewHTTP(t, proxytest.WithAuth("a", "b"))
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	p, err := New(context.Background(), Options{CheckURL: srv.URL + "/generate_204", TLS: tlsConf, Tick: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join([]string{httpP.URL(), socksP.URL(), bareSocks.Addr(), "a:b@" + bareHTTP.Addr(), "http://" + deadAddr}, "\n")
	if res, err := p.AddText(text); err != nil || res.Added != 5 {
		t.Fatalf("add: %+v %v", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Close()
	waitFor(t, "checks", func() bool { s := p.Stats(); return s.Healthy == 4 && s.Cooling == 1 })
	byAddr := map[string]Info{}
	for _, in := range p.List() {
		byAddr[in.Addr] = in
	}
	if s := byAddr[bareSocks.Addr()].Scheme; s != "socks5" {
		t.Errorf("bare SOCKS proxy detected as %q", s)
	}
	if s := byAddr[bareHTTP.Addr()].Scheme; s != "http" {
		t.Errorf("bare HTTP proxy detected as %q", s)
	}
	if in := byAddr[socksP.Addr()]; in.Latency <= 0 || !in.Auth || in.State != StateHealthy {
		t.Errorf("socks with auth: %+v", in)
	}
	if in := byAddr[deadAddr]; in.State != StateCooling || in.LastError == "" || strings.Contains(in.LastError, "pw") {
		t.Errorf("dead proxy: %+v", in)
	}
	for _, px := range []*proxytest.Proxy{httpP, socksP} {
		if got := px.Targets(); len(got) == 0 || got[0] != srv.Listener.Addr().String() {
			t.Errorf("%s tunnelled to %v", px.Addr(), got)
		}
	}
}

func TestHealthCheckVerifiesTLS(t *testing.T) {
	srv, _ := checkTarget(t)
	httpP := proxytest.NewHTTP(t)
	// System roots do not trust the test server: a tunnel to it must fail,
	// which is what an intercepting proxy looks like.
	p, _ := New(context.Background(), Options{CheckURL: srv.URL + "/generate_204"})
	_, _, err := p.check(context.Background(), Entry{Scheme: "http", Host: "127.0.0.1", Port: portOf(t, httpP.Addr())})
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v, want a certificate error", err)
	}
}

func portOf(t *testing.T, addr string) int {
	_, ps, _ := net.SplitHostPort(addr)
	var n int
	_, _ = fmt.Sscan(ps, &n)
	return n
}

/* --- sources, file, persistence --------------------------------------- */

func TestSourcesFetchAndCap(t *testing.T) {
	var big bool
	lists := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if big {
			_, _ = w.Write([]byte(strings.Repeat("8.8.8.8:3128\n", MaxListBytes/13+100)))
			return
		}
		_, _ = w.Write([]byte("8.8.8.8:3128\n1.0.0.1:1080\n10.0.0.1:80\nrubbish\n"))
	}))
	defer lists.Close()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	p, err := New(context.Background(), Options{Store: st, Sources: []string{"socks5=" + lists.URL + "/env.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := p.AddSource(ctx, lists.URL+"/ui/http.txt"); err != nil {
		t.Fatal(err)
	}
	if err := p.AddSource(ctx, lists.URL+"/ui/http.txt"); err == nil {
		t.Fatal("duplicate source accepted")
	}
	for _, s := range p.sources {
		p.fetchSource(ctx, s)
	}
	srcs := p.Sources()
	if len(srcs) != 2 || !srcs[0].FromEnv || srcs[0].Scheme != "socks5" || srcs[1].Scheme != "http" {
		t.Fatalf("sources %+v", srcs)
	}
	// Both lists name the same two public proxies; the first fetch owns them.
	if srcs[0].Count+srcs[1].Count != 2 || srcs[0].LastFetch.IsZero() || srcs[0].LastError != "" {
		t.Fatalf("counts %+v", srcs)
	}
	if st := p.Stats(); st.Total != 2 || st.Unchecked != 2 {
		t.Fatalf("stats %+v", st)
	}
	if err := p.RemoveSource(ctx, srcs[0].URL); err == nil {
		t.Fatal("removed an env source")
	}
	big = true
	p.fetchSource(ctx, p.sources[srcs[1].URL])
	if e := p.Sources()[1].LastError; !strings.Contains(e, "larger than") {
		t.Fatalf("size cap: %q", e)
	}
	// The UI source survives a restart with its status; the env one does not.
	p.flush(ctx)
	p2, err := New(ctx, Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if s := p2.Sources(); len(s) != 1 || s[0].URL != lists.URL+"/ui/http.txt" || s[0].LastError == "" {
		t.Fatalf("after restart: %+v", s)
	}
	if err := p2.RemoveSource(ctx, lists.URL+"/ui/http.txt"); err != nil {
		t.Fatal(err)
	}
	if s := p2.Sources(); len(s) != 0 {
		t.Fatalf("after remove: %+v", s)
	}
}

func TestProxiesFileReload(t *testing.T) {
	file := filepath.Join(t.TempDir(), "proxies.txt")
	write := func(s string, mod time.Time) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(file, mod, mod)
	}
	t0 := time.Now().Add(-time.Hour)
	write("# mine\n10.0.0.5:3128\nsocks5://u:p@192.168.1.9:1080\n", t0)
	p, _ := New(context.Background(), Options{File: file})
	ctx := context.Background()
	p.reloadFile(ctx)
	if st := p.Stats(); st.Total != 2 {
		t.Fatalf("loaded %+v", st)
	}
	p.reloadFile(ctx) // unchanged: nothing happens
	write("10.0.0.5:3128\n10.0.0.6:3128\n", t0.Add(time.Minute))
	p.reloadFile(ctx)
	var addrs []string
	for _, in := range p.List() {
		if in.Source != SourceFile {
			t.Fatalf("source %q", in.Source)
		}
		addrs = append(addrs, in.Addr)
	}
	if strings.Join(sortStrings(addrs), ",") != "10.0.0.5:3128,10.0.0.6:3128" {
		t.Fatalf("after edit: %v", addrs)
	}
	_ = os.Remove(file)
	p.reloadFile(ctx)
	if st := p.Stats(); st.Total != 0 {
		t.Fatalf("after delete: %+v", st)
	}
}

func sortStrings(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestStatsPersistAndDelete(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	p := healthyPool(t, 2, Options{Store: st})
	ls, _ := p.Lease(ctx, 1, "")
	ls[0].Report(true, 4<<20, 2*time.Second, 200)
	ls[0].Report(false, 0, 0, 403)
	ls[0].Release()
	p.Close() // flushes
	p2, err := New(ctx, Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, in := range p2.List() {
		if in.Addr == ls[0].Addr() {
			found = true
			if in.Successes != 2 || in.Failures != 1 || in.BytesPerSec == 0 || in.State != StateCooling || in.Scheme != "http" {
				t.Fatalf("reloaded %+v", in)
			}
		}
	}
	if !found {
		t.Fatal("proxy not persisted")
	}
	id := p2.List()[0].ID
	if err := p2.Delete(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := p2.Delete(ctx, []string{id}); err == nil {
		t.Fatal("deleting twice succeeded")
	}
	if err := p2.SetDisabled(p2.List()[0].ID, true); err != nil || p2.Stats().Disabled != 1 {
		t.Fatal("disable")
	}
	p3, _ := New(ctx, Options{Store: st})
	if s := p3.Stats(); s.Total != 1 {
		t.Fatalf("after delete and restart: %+v", s)
	}
}

// A proxy that passes health checks but fails every download must keep
// backing off: the checks make it leasable again, never erase the streak.
func TestCheckSuccessKeepsDownloadStreak(t *testing.T) {
	now := time.Now()
	px := &proxy{state: StateHealthy}
	var waits []time.Duration
	for range 4 {
		px.record(now, false, 0, 0, 0, 0, "download failed", false)
		waits = append(waits, px.cooldown.Sub(now))
		px.record(now, true, 0, 0, 30*time.Millisecond, 0, "", true) // check passes
		if px.state != StateHealthy || px.lastErr != "download failed" {
			t.Fatalf("after check: %s %q", px.state, px.lastErr)
		}
	}
	if fmt.Sprint(waits) != fmt.Sprint([]time.Duration{20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}) {
		t.Fatalf("cooldowns %v", waits)
	}
	px.record(now, false, 0, 0, 0, 0, "download failed", false)
	if px.state != StateDead {
		t.Fatalf("state %s after %d download failures", px.state, px.consec)
	}
	px.record(now, true, 1<<20, time.Second, 0, 200, "", false) // a real download clears it
	if px.consec != 0 || px.dlFail || px.lastErr != "" {
		t.Fatalf("after download success: %+v", px)
	}
}

func TestChooserPenalizeAndNoTopUp(t *testing.T) {
	p := healthyPool(t, 3, Options{PerProxy: 1})
	ls, _ := p.Lease(context.Background(), 1, "")
	c := p.NewChooser(ls, "", ChooserOptions{NoTopUp: true})
	defer c.Close()
	u, rep, _ := c.Pick(context.Background(), 1, 0)
	rep(false, 0, StatusCanceled) // a refusal: no verdict
	for range retireAfter {
		c.Penalize(u, 403)
	}
	if _, _, err := c.Pick(context.Background(), 2, 0); !errors.Is(err, ErrNoProxies) {
		t.Fatalf("retired single proxy and no top-up: %v", err)
	}
	if st := p.Stats(); st.InUse != 0 || st.Cooling != 1 {
		t.Fatalf("stats %+v", st)
	}
}

// A proxy caught intercepting TLS is dead at once, stays out of scheduled
// checks (it would pass the check URL it chooses not to intercept), and the
// ban survives a restart; only a manual re-check can clear it.
func TestTamperedProxyIsBannedAtOnce(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	p := healthyPool(t, 2, Options{Store: st, PerProxy: 1})
	ls, _ := p.Lease(context.Background(), 1, "")
	var logs []string
	c := p.NewChooser(ls, "", ChooserOptions{Logf: func(_, m string) { logs = append(logs, m) }})
	u, rep, _ := c.Pick(context.Background(), 1, 0)
	rep(false, 0, StatusTampered)
	c.Penalize(u, StatusTampered) // a second report is not a second log line
	if len(logs) != 1 || !strings.Contains(logs[0], "intercepts TLS") {
		t.Fatalf("logs %v", logs)
	}
	c.Close()
	check := func(p *Pool) *proxy {
		p.mu.Lock()
		defer p.mu.Unlock()
		px := p.proxies[ls[0].px.id]
		if px.state != StateDead || !px.tampered || !strings.HasPrefix(px.lastErr, "TLS interception") {
			t.Fatalf("after tamper: %s %v %q", px.state, px.tampered, px.lastErr)
		}
		if p.due(px, time.Now().Add(48*time.Hour)) || px.leasable(time.Now().Add(48*time.Hour)) {
			t.Fatal("a banned proxy is checked or leased again by itself")
		}
		return px
	}
	check(p)
	p.Close()
	p2, _ := New(context.Background(), Options{Store: st})
	px := check(p2)
	_ = p2.Check([]string{px.id})
	p2.mu.Lock()
	defer p2.mu.Unlock()
	if !p2.due(px, time.Now()) {
		t.Fatal("a manual re-check should still run")
	}
}

// Found live: a ban was lifted by a piece that was already in flight through
// the proxy when the ban landed, and "check all" re-checked banned proxies,
// whose passing checks unbanned them. Only a check asked for by name may.
func TestTLSBanSurvivesLateSuccessesAndCheckAll(t *testing.T) {
	p := healthyPool(t, 2, Options{PerProxy: 2})
	ls, _ := p.Lease(context.Background(), 1, "")
	c := p.NewChooser(ls, "", ChooserOptions{})
	_, late, _ := c.Pick(context.Background(), 1, 0)
	_, tamper, _ := c.Pick(context.Background(), 2, 0)
	tamper(false, 0, StatusTampered)
	late(true, 8<<20, 206) // the other piece finishes after the ban
	c.Close()

	p.mu.Lock()
	px := p.proxies[ls[0].px.id]
	if !px.tampered || px.state != StateDead {
		p.mu.Unlock()
		t.Fatalf("late success lifted the ban: %s tampered=%v", px.state, px.tampered)
	}
	px.record(time.Now(), true, 0, 0, time.Millisecond, 0, "", true) // a scheduled check passing
	if !px.tampered {
		p.mu.Unlock()
		t.Fatal("a scheduled check lifted the ban")
	}
	p.mu.Unlock()

	_ = p.Check(nil) // check all
	p.mu.Lock()
	if px.force || p.due(px, time.Now()) {
		p.mu.Unlock()
		t.Fatal("check all queued a banned proxy")
	}
	p.mu.Unlock()

	_ = p.Check([]string{px.id}) // by name
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.due(px, time.Now()) {
		t.Fatal("a re-check by name should run")
	}
	px.record(time.Now(), true, 0, 0, time.Millisecond, 0, "", true)
	if px.tampered {
		t.Fatal("a passing re-check by name should lift the ban")
	}
}

// Raising the cap (or a Reload) refetches lists that were cut short, and
// making room never evicts a proxy banned for TLS interception.
func TestReloadAfterRaisingCapAndBansSurviveEviction(t *testing.T) {
	const list = "https://list.test/a.txt"
	p := healthyPool(t, 2, Options{PerProxy: 1, SourceInterval: time.Hour})
	p.mu.Lock()
	p.sources[list] = &source{url: list, lastFetch: time.Now()}
	p.order = append(p.order, list)
	for _, px := range p.proxies { // both come from the list; one is banned
		px.source = list
	}
	for _, px := range p.proxies {
		px.state, px.tampered, px.deadSince = StateDead, true, time.Now().Add(-48*time.Hour)
		break
	}
	if p.makeRoom() {
		p.mu.Unlock()
		t.Fatal("makeRoom evicted a banned proxy")
	}
	p.mu.Unlock()
	p.evict(context.Background(), time.Now())
	p.mu.Lock()
	banned := 0
	for _, px := range p.proxies {
		if px.tampered {
			banned++
		}
	}
	p.mu.Unlock()
	if banned != 1 {
		t.Fatal("evict dropped a banned proxy")
	}

	if err := p.RefreshSource("https://nope.test/list.txt"); err == nil {
		t.Fatal("unknown list reloaded")
	}
	cur := p.live
	cur.Max = p.live.Max + 1000
	p.SetLive(cur)
	p.mu.Lock()
	defer p.mu.Unlock()
	for u, s := range p.sources {
		if !s.force {
			t.Fatalf("raising the cap did not reload %s", u)
		}
	}
}
