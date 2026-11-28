package webtest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/web"
)

// Proxies is an in-memory web.Proxies: a pool of mixed-state proxies with
// long errors, and a few lists, for the demo and the page tests.
type Proxies struct {
	mu      sync.Mutex
	list    []web.ProxyInfo
	sources []web.ProxySource
	next    int

	Reloaded []string // ReloadSource calls, "" for all lists
}

var proxyErrors = []string{
	"dial tcp 203.0.113.9:8080: i/o timeout",
	"proxy answered 407 Proxy Authentication Required for CONNECT cdn.example.com:443",
	"tls: failed to verify certificate: x509: certificate signed by unknown authority (possibly because of \"crypto/rsa: verification error\" while trying to verify candidate authority certificate \"proxy-mitm-ca\"); the proxy is intercepting TLS and was banned",
	"socks connect tcp 198.51.100.20:1080->example.com:443: unknown error connection not allowed by ruleset",
	"read tcp 10.0.0.2:51234->198.51.100.77:3128: read: connection reset by peer",
}

// NewProxies seeds n proxies in every state (n < 5 is raised to 5).
func NewProxies(n int) *Proxies {
	n = max(n, 5)
	rng := rand.New(rand.NewPCG(3, 5))
	now := time.Now()
	p := &Proxies{next: n}
	srcs := []string{"manual", "file", "https://raw.githubusercontent.com/example/proxy-list/main/http.txt", "https://lists.example.org/socks5.txt"}
	schemes := []string{"http", "socks5", "https", "socks5h", ""}
	for i := range n {
		info := web.ProxyInfo{
			ID: fmt.Sprintf("p%04d", i), Scheme: schemes[rng.IntN(len(schemes))],
			Addr:   fmt.Sprintf("%d.%d.%d.%d:%d", 20+rng.IntN(180), rng.IntN(255), rng.IntN(255), 1+rng.IntN(254), []int{80, 3128, 8080, 1080, 8888}[rng.IntN(5)]),
			Auth:   rng.IntN(7) == 0,
			Source: srcs[rng.IntN(len(srcs))],
		}
		checked := now.Add(-time.Duration(rng.IntN(7200)) * time.Second)
		switch r := rng.IntN(100); {
		case r < 8:
			info.State = web.ProxyUnchecked
			info.Scheme = ""
		case r < 55:
			info.State = web.ProxyHealthy
			info.LatencyMS = int64(60 + rng.IntN(1800))
			info.Score = 0.45 + rng.Float64()*0.55
			info.Successes, info.Failures = int64(5+rng.IntN(400)), int64(rng.IntN(20))
			info.LastChecked = &checked
			if rng.IntN(9) == 0 {
				info.InUse = 1
				info.BytesPerSec = 1_200_000 * rng.Float64()
			}
		case r < 70:
			info.State = web.ProxyCooling
			info.Score = 0.2 + rng.Float64()*0.3
			info.Successes, info.Failures = int64(rng.IntN(40)), int64(3+rng.IntN(30))
			info.LastError = proxyErrors[rng.IntN(len(proxyErrors))]
			until := now.Add(time.Duration(30+rng.IntN(600)) * time.Second)
			info.LastChecked, info.CooldownUntil = &checked, &until
		case r < 93:
			info.State = web.ProxyDead
			info.Score = rng.Float64() * 0.15
			info.Failures = int64(10 + rng.IntN(80))
			info.LastError = proxyErrors[rng.IntN(len(proxyErrors))]
			info.LastChecked = &checked
		default:
			info.State = web.ProxyDisabled
			info.Score = rng.Float64() * 0.6
			info.Successes = int64(rng.IntN(100))
			info.LastChecked = &checked
		}
		p.list = append(p.list, info)
	}
	fetched := now.Add(-20 * time.Minute)
	p.sources = []web.ProxySource{
		{URL: srcs[2], Scheme: "", LastFetch: &fetched, Count: 90},
		{URL: "socks5=" + srcs[3], Scheme: "socks5", LastFetch: &fetched, LastError: "GET https://lists.example.org/socks5.txt: 503 Service Unavailable", Count: 41},
		{URL: "https://env.example.net/proxies.txt", FromEnv: true, Count: 12},
	}
	return p
}

func (p *Proxies) Stats(context.Context) (web.ProxyStats, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var s web.ProxyStats
	s.Total = len(p.list)
	for _, x := range p.list {
		switch x.State {
		case web.ProxyHealthy:
			s.Healthy++
		case web.ProxyCooling:
			s.Cooling++
		case web.ProxyDead:
			s.Dead++
		case web.ProxyUnchecked:
			s.Unchecked++
		case web.ProxyDisabled:
			s.Disabled++
		}
		if x.InUse > 0 {
			s.InUse++
		}
	}
	return s, nil
}

func (p *Proxies) List(context.Context) ([]web.ProxyInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]web.ProxyInfo(nil), p.list...), nil
}

func (p *Proxies) Add(_ context.Context, text string) (web.ProxyAddResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var res web.ProxyAddResult
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !strings.Contains(l, ":") {
			res.Invalid++
			continue
		}
		p.next++
		p.list = append(p.list, web.ProxyInfo{ID: fmt.Sprintf("p%04d", p.next), Addr: l, Source: "manual", State: web.ProxyUnchecked})
		res.Added++
	}
	return res, nil
}

func (p *Proxies) Delete(_ context.Context, ids []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		found := false
		for i, x := range p.list {
			if x.ID == id {
				p.list = append(p.list[:i], p.list[i+1:]...)
				found = true
				break
			}
		}
		if !found {
			return core.ErrNotFound
		}
	}
	return nil
}

func (p *Proxies) SetDisabled(_ context.Context, id string, disabled bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.list {
		if p.list[i].ID == id {
			if disabled {
				p.list[i].State = web.ProxyDisabled
			} else {
				p.list[i].State = web.ProxyUnchecked
			}
			return nil
		}
	}
	return core.ErrNotFound
}

func (p *Proxies) Check(context.Context, []string) error { return nil }

func (p *Proxies) Sources(context.Context) ([]web.ProxySource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]web.ProxySource(nil), p.sources...), nil
}

func (p *Proxies) AddSource(_ context.Context, u string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !strings.Contains(u, "://") {
		return fmt.Errorf("%w: not a URL", core.ErrInvalid)
	}
	p.sources = append(p.sources, web.ProxySource{URL: u})
	return nil
}

func (p *Proxies) RemoveSource(_ context.Context, u string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, s := range p.sources {
		if s.URL == u {
			if s.FromEnv {
				return fmt.Errorf("%w: set in the environment", core.ErrInvalid)
			}
			p.sources = append(p.sources[:i], p.sources[i+1:]...)
			return nil
		}
	}
	return core.ErrNotFound
}

// ReloadSource records the reload; "" reloads every list.
func (p *Proxies) ReloadSource(_ context.Context, u string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if u == "" {
		p.Reloaded = append(p.Reloaded, "")
		return nil
	}
	for _, s := range p.sources {
		if s.URL == u {
			p.Reloaded = append(p.Reloaded, u)
			return nil
		}
	}
	return fmt.Errorf("%w: no such list", core.ErrNotFound)
}
