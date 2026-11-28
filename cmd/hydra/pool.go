package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/extract"
	"github.com/Battleroid/hydra/internal/media"
	"github.com/Battleroid/hydra/internal/proxypool"
	"github.com/Battleroid/hydra/internal/queue"
	"github.com/Battleroid/hydra/internal/web"
)

/* --- proxy pool → queue and media ----------------------------------- */

// poolSession is one job attempt's leases. single: one proxy that the
// resolver and the downloader both go through (signed links are often tied
// to the address that fetched the page). spread: PoolSpread proxies behind a
// chooser for the download's pieces (plus the job's own route with direct
// mix); the resolve stays on the rule's route. direct: no proxies, the pieces
// go over the job's own route (fallback). Leases are taken when the session
// opens and released by Close, which the queue calls when the attempt ends,
// cancel included.
type poolSession struct {
	mode     string // queue.PoolSingle, PoolSpread or PoolDirect
	direct   string // queue.DirectNever, DirectFallback or DirectMix
	perProxy int
	logf     func(level, msg string)
	single   *proxypool.Lease
	chooser  *proxypool.Chooser // nil for a direct session
	pieces   media.ProxyChooser // the download's Spec.Pieces

	mu       sync.Mutex
	reported bool
	secrets  []string // proxy URLs and passwords to keep out of logs
}

// directSession carries a pool job over its own route.
func directSession(direct string, width int, logf func(level, msg string)) *poolSession {
	return &poolSession{mode: queue.PoolDirect, direct: direct, logf: logf, pieces: media.DirectPieces{N: width}}
}

func poolOpener(pool *proxypool.Pool, live liveFunc) queue.PoolOpener {
	return func(ctx context.Context, _, host, mode, direct string, logf func(level, msg string)) (queue.PoolSession, error) {
		v := live()
		if mode == queue.PoolDirect {
			return directSession(direct, v.Segments, logf), nil
		}
		if !v.PoolEnabled {
			return nil, fmt.Errorf("%w: it is switched off in settings", queue.ErrPoolOff)
		}
		perProxy := max(v.PoolPerProxy, 1)
		s := &poolSession{mode: mode, direct: direct, perProxy: perProxy, logf: logf}
		// noneLeased: with direct fallback a job with nothing to lease runs
		// direct instead of failing.
		noneLeased := func(err error) (queue.PoolSession, error) {
			if direct == queue.DirectNever || !errors.Is(err, proxypool.ErrNoProxies) || ctx.Err() != nil {
				return nil, err
			}
			logf("warn", "proxy pool ("+mode+"): "+err.Error()+"; direct is "+direct+", so this job runs direct")
			return directSession(direct, v.Segments, logf), nil
		}
		switch mode {
		case queue.PoolSingle:
			ls, err := pool.Lease(ctx, 1, host)
			if err != nil {
				return noneLeased(err)
			}
			s.single = ls[0]
			s.addSecret(ls[0].URL())
			// Its pieces still go through a chooser, for the stall timeout, range
			// checks, credential scoping and per-piece scoring; never topped up,
			// since the link may be tied to this one proxy's address.
			s.chooser = pool.NewChooser(ls, host, proxypool.ChooserOptions{NoTopUp: true, PerProxy: perProxy, Logf: s.scrubbedLog})
			logf("info", "proxy pool (single): resolving and downloading through "+ls[0].Addr())
		case queue.PoolSpread:
			want := max(v.PoolSpread, 1)
			ls, err := pool.Lease(ctx, want, host)
			if err != nil {
				return noneLeased(err)
			}
			addrs := make([]string, len(ls))
			for i, l := range ls {
				addrs[i] = l.Addr()
				s.addSecret(l.URL())
			}
			mix := direct == queue.DirectMix
			s.chooser = pool.NewChooser(ls, host, proxypool.ChooserOptions{Want: want, PerProxy: perProxy, Mix: mix, Logf: s.scrubbedLog})
			line := "proxy pool (spread): pieces over " + strconv.Itoa(len(ls)) + " proxies: " + strings.Join(addrs, ", ")
			if mix {
				line += ", and the direct connection (direct: mix)"
			}
			logf("info", line)
		default:
			return nil, errors.New("unknown pool mode " + mode)
		}
		s.pieces = s.chooser
		return s, nil
	}
}

func (s *poolSession) scrubbedLog(level, msg string) { s.logf(level, s.Scrub(msg)) }

func (s *poolSession) addSecret(proxyURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append(s.secrets, proxyURL)
	if u, err := url.Parse(proxyURL); err == nil && u.User != nil {
		if p, ok := u.User.Password(); ok && len(p) >= 3 {
			s.secrets = append(s.secrets, p, url.QueryEscape(p))
		}
	}
}

// Proxy implements queue.PoolSession.
func (s *poolSession) Proxy() string {
	if s.single != nil {
		return s.single.URL()
	}
	return ""
}

// Scrub implements queue.PoolSession: proxy URLs become host:port and
// passwords disappear.
func (s *poolSession) Scrub(msg string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sec := range s.secrets {
		if !strings.Contains(msg, sec) {
			continue
		}
		repl := "…"
		if u, err := url.Parse(sec); err == nil && u.Host != "" {
			repl = u.Host
		}
		msg = strings.ReplaceAll(msg, sec, repl)
	}
	return msg
}

// reportDownload settles a single-mode download with the lease. Its pieces
// already reported through the chooser; what is left is a failure outside
// them (a manifest or probe through the same proxy) that looks like the
// proxy's.
func (s *poolSession) reportDownload(_ int64, _ time.Duration, err error) {
	if s.single == nil {
		return
	}
	s.mu.Lock()
	s.reported = true
	s.mu.Unlock()
	var he *media.HTTPError
	if ok, status := outcome(err); !ok && status == 0 && !errors.As(err, &he) && looksLikeNetwork(err) {
		s.single.ReportErr(false, 0, 0, 0, s.Scrub(errText(err)))
	}
}

// Close implements queue.PoolSession. A single-mode attempt that never got
// to download (the resolve failed) still reports, when the failure looks
// like the proxy's.
func (s *poolSession) Close(err error) {
	if s.single != nil {
		s.mu.Lock()
		reported := s.reported
		s.mu.Unlock()
		if !reported && err != nil {
			if ok, status := outcome(err); !ok && status == 0 && looksLikeNetwork(err) {
				s.single.ReportErr(false, 0, 0, 0, s.Scrub(errText(err)))
			}
		}
		s.single.Release()
	}
	if s.chooser != nil {
		s.chooser.Close()
	}
}

// outcome maps an attempt error to a lease report: ok, or the failing HTTP
// status (0: the connection or content; StatusCanceled: no verdict).
func outcome(err error) (bool, int) {
	var he *media.HTTPError
	switch {
	case err == nil:
		return true, 200
	case errors.Is(err, media.ErrCanceled), errors.Is(err, context.Canceled):
		return false, proxypool.StatusCanceled
	case errors.Is(err, media.ErrDRM), errors.Is(err, extract.ErrDRM), errors.Is(err, extract.ErrNoMedia), errors.Is(err, core.ErrInvalid):
		return false, proxypool.StatusCanceled // the site, not the proxy
	case errors.As(err, &he):
		return false, he.Status
	}
	return false, 0
}

// looksLikeNetwork: a resolve failure that a dead proxy would explain.
func looksLikeNetwork(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"proxy", "connection refused", "connection reset", "timeout", "eof", "tls:", "no route"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// isIPBound: a spread download refused as IP-bound (queue falls back to single).
func isIPBound(err error) bool { return errors.Is(err, media.ErrIPBound) }

// isProxyFailure: a single-mode failure the pool proxy explains: nothing left
// to carry the pieces, or a connection failure that is not an HTTP answer.
// With a direct mode other than never the queue then goes direct.
func isProxyFailure(err error) bool {
	if errors.Is(err, proxypool.ErrNoProxies) {
		return true
	}
	if ok, status := outcome(err); ok || status != 0 {
		return false // an HTTP answer, or no verdict (cancel, DRM, no media)
	}
	var he *media.HTTPError
	return !errors.As(err, &he) && looksLikeNetwork(err)
}

/* --- proxy pool → web ------------------------------------------------ */

type proxiesAdapter struct{ p *proxypool.Pool }

var _ web.Proxies = proxiesAdapter{}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (a proxiesAdapter) Stats(context.Context) (web.ProxyStats, error) {
	s := a.p.Stats()
	return web.ProxyStats{Total: s.Total, Healthy: s.Healthy, Cooling: s.Cooling, Dead: s.Dead,
		Unchecked: s.Unchecked, Disabled: s.Disabled, InUse: s.InUse}, nil
}

func (a proxiesAdapter) List(context.Context) ([]web.ProxyInfo, error) {
	list := a.p.List()
	out := make([]web.ProxyInfo, len(list))
	for i, in := range list {
		var cool *time.Time
		if in.State == proxypool.StateCooling || in.State == proxypool.StateDead {
			cool = timePtr(in.Cooldown)
		}
		out[i] = web.ProxyInfo{
			ID: in.ID, Scheme: in.Scheme, Addr: in.Addr, Auth: in.Auth, Source: in.Source, State: string(in.State),
			LatencyMS: in.Latency.Milliseconds(), Score: in.Score, Successes: in.Successes, Failures: in.Failures,
			BytesPerSec: in.BytesPerSec, InUse: in.InUse, LastError: in.LastError,
			LastChecked: timePtr(in.LastChecked), CooldownUntil: cool,
		}
	}
	return out, nil
}

func (a proxiesAdapter) Add(_ context.Context, text string) (web.ProxyAddResult, error) {
	r, err := a.p.AddText(text)
	return web.ProxyAddResult{Added: r.Added, Duplicate: r.Duplicate, Invalid: r.Invalid, Skipped: r.Skipped}, err
}

func (a proxiesAdapter) Delete(ctx context.Context, ids []string) error { return a.p.Delete(ctx, ids) }

func (a proxiesAdapter) SetDisabled(_ context.Context, id string, disabled bool) error {
	return a.p.SetDisabled(id, disabled)
}

func (a proxiesAdapter) Check(_ context.Context, ids []string) error { return a.p.Check(ids) }

func (a proxiesAdapter) Sources(context.Context) ([]web.ProxySource, error) {
	list := a.p.Sources()
	out := make([]web.ProxySource, len(list))
	for i, s := range list {
		out[i] = web.ProxySource{URL: s.URL, Scheme: s.Scheme, FromEnv: s.FromEnv, LastFetch: timePtr(s.LastFetch),
			LastError: s.LastError, Count: s.Count}
	}
	return out, nil
}

func (a proxiesAdapter) AddSource(ctx context.Context, u string) error { return a.p.AddSource(ctx, u) }

func (a proxiesAdapter) RemoveSource(ctx context.Context, u string) error {
	return a.p.RemoveSource(ctx, u)
}

func (a proxiesAdapter) ReloadSource(_ context.Context, u string) error {
	return a.p.RefreshSource(u)
}
