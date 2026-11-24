package proxypool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/media"
)

// Health checks. Each check fetches Options.CheckURL, an HTTPS URL, through
// the proxy: for an HTTP proxy that is a CONNECT tunnel, for SOCKS a SOCKS
// CONNECT, and in both cases the TLS handshake runs end to end against the
// system roots (or Options.TLS). A proxy that intercepts TLS, rewrites the
// answer or cannot tunnel fails. The answer must be 2xx and at most
// maxCheckBody bytes. A proxy whose scheme is unknown (a bare ip:port) is
// tried as HTTP, then SOCKS5; the first that works sticks.

const maxCheckBody = 64 << 10

// due reports whether a proxy wants a check now. Caller holds p.mu.
func (p *Pool) due(px *proxy, now time.Time) bool {
	switch {
	case px.checking || px.disabled:
		return false
	case px.tampered && !px.unban:
		return false // banned: an interceptor passes any check it chooses to
	case px.force:
		return true
	case px.leases > 0:
		return false // its downloads report fresher news than a check would
	case px.state == "":
		return true
	case px.state == StateHealthy:
		return now.Sub(px.lastChecked) >= p.live.CheckInterval
	default: // cooling or dead: once the bench time is up
		return !now.Before(px.cooldown)
	}
}

// scheduleChecks starts checks for due proxies, at most MaxChecks at once,
// forced ones and never-checked ones first.
func (p *Pool) scheduleChecks(ctx context.Context, now time.Time) {
	p.mu.Lock()
	var due []*proxy
	for _, px := range p.proxies {
		if p.due(px, now) {
			due = append(due, px)
		}
	}
	rank := func(px *proxy) int {
		switch {
		case px.force:
			return 0
		case px.state == "":
			return 1
		case px.state == StateHealthy:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(due, func(a, b *proxy) int { return rank(a) - rank(b) })
	var start []*proxy
	for _, px := range due {
		if p.checking >= p.o.MaxChecks {
			break
		}
		px.checking, px.force = true, false
		p.checking++
		start = append(start, px)
	}
	p.mu.Unlock()
	for _, px := range start {
		p.wg.Go(func() { p.runCheck(ctx, px) })
	}
}

func (p *Pool) runCheck(ctx context.Context, px *proxy) {
	p.mu.Lock()
	e := px.Entry
	p.mu.Unlock()
	scheme, latency, err := p.check(ctx, e)
	now := p.o.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checking--
	px.checking = false
	if ctx.Err() != nil {
		return
	}
	px.lastChecked = now
	px.dirty = true
	if err != nil {
		px.record(now, false, 0, 0, 0, 0, "check: "+err.Error(), true)
	} else {
		if px.Scheme == "" {
			px.Scheme = scheme
		}
		px.record(now, true, 0, 0, latency, 0, "", true)
	}
	px.unban = false
	p.signal()
}

// check runs one health check and returns the scheme that worked.
func (p *Pool) check(ctx context.Context, e Entry) (string, time.Duration, error) {
	schemes := []string{e.Scheme}
	if e.Scheme == "" {
		schemes = []string{"http", "socks5"}
	}
	var errs []string
	for _, s := range schemes {
		lat, err := p.checkVia(ctx, e.URL(s))
		if err == nil {
			return s, lat, nil
		}
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		errs = append(errs, s+": "+err.Error())
	}
	return "", 0, errors.New(strings.Join(errs, "; "))
}

func (p *Pool) checkVia(ctx context.Context, proxyURL string) (time.Duration, error) {
	tr, err := media.NewProxyTransport(proxyURL)
	if err != nil {
		return 0, err
	}
	defer tr.CloseIdleConnections()
	tr.DisableKeepAlives = true
	tr.ForceAttemptHTTP2 = false
	if p.o.TLS != nil {
		tr.TLSClientConfig = p.o.TLS.Clone()
	}
	ctx, cancel := context.WithTimeout(ctx, p.o.CheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.o.CheckURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "hydra-proxy-check/1")
	start := time.Now()
	resp, err := (&http.Client{Transport: tr, CheckRedirect: noRedirect}).Do(req)
	if err != nil {
		return 0, scrub(err, proxyURL)
	}
	defer func() { _ = resp.Body.Close() }()
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxCheckBody+1))
	lat := time.Since(start)
	switch {
	case err != nil:
		return 0, fmt.Errorf("reading the answer: %w", err)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return 0, fmt.Errorf("check URL answered HTTP %d", resp.StatusCode)
	case n > maxCheckBody:
		return 0, errors.New("check URL answered with an unexpectedly large body")
	}
	return lat, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// scrub removes the proxy URL (and so its password) from an error message;
// net/http includes it in proxyconnect errors.
func scrub(err error, proxyURL string) error {
	msg := err.Error()
	if proxyURL != "" {
		msg = strings.ReplaceAll(msg, proxyURL, "proxy")
	}
	return errors.New(msg)
}
