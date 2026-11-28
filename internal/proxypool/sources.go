package proxypool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/store"
)

/* --- free lists ------------------------------------------------------- */

// scheduleSources fetches lists whose refresh is due, one goroutine each.
func (p *Pool) scheduleSources(ctx context.Context, now time.Time) {
	p.mu.Lock()
	var due []*source
	for _, u := range p.order {
		s := p.sources[u]
		if s == nil || s.fetching {
			continue
		}
		if s.force || now.Sub(s.lastFetch) >= p.o.SourceInterval {
			s.fetching, s.force = true, false
			due = append(due, s)
		}
	}
	p.mu.Unlock()
	for _, s := range due {
		p.wg.Go(func() { p.fetchSource(ctx, s) })
	}
}

func (p *Pool) fetchSource(ctx context.Context, s *source) {
	res, err := p.download(ctx, s.url, s.scheme)
	now := p.o.Now()
	p.mu.Lock()
	s.fetching = false
	if ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	s.lastFetch = now
	s.lastErr = ""
	var c AddResult
	if err != nil {
		s.lastErr = truncate(err.Error(), 300)
	} else {
		c = p.add(res.Entries, s.url, now)
		c.Invalid = res.Invalid
		if c.Skipped > 0 {
			s.lastErr = fmt.Sprintf("%d proxies skipped: the pool is full or they were evicted lately", c.Skipped)
		}
	}
	_, live := p.sources[s.url]
	row := store.ProxySourceRow{URL: s.url, Scheme: s.scheme, AddedAt: s.added, LastFetch: s.lastFetch, LastError: s.lastErr}
	fromEnv := s.fromEnv
	p.mu.Unlock()
	if err != nil {
		p.o.Log.Warn("proxy list fetch failed", "url", s.url, "err", err)
	} else {
		p.o.Log.Info("proxy list fetched", "url", s.url, "entries", len(res.Entries), "added", c.Added, "invalid", c.Invalid)
	}
	if live && !fromEnv && p.o.Store != nil {
		if err := p.o.Store.PutProxySource(context.WithoutCancel(ctx), row); err != nil {
			p.o.Log.Warn("save proxy list status", "err", err)
		}
	}
}

// download fetches and parses a free list. Only public IP literals are
// accepted from it (see publicAddr).
func (p *Pool) download(ctx context.Context, listURL, scheme string) (ListResult, error) {
	ctx, cancel := context.WithTimeout(ctx, p.o.SourceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	if err != nil {
		return ListResult{}, err
	}
	req.Header.Set("User-Agent", "hydra-proxy-list/1")
	resp, err := p.o.SourceClient.Do(req)
	if err != nil {
		return ListResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return ListResult{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxListBytes {
		return ListResult{}, fmt.Errorf("the list is larger than %d MiB", MaxListBytes>>20)
	}
	return ParseList(resp.Body, scheme, true)
}

// Sources lists the free lists with their status and proxy counts.
func (p *Pool) Sources() []SourceInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	counts := map[string]int{}
	for _, px := range p.proxies {
		counts[px.source]++
	}
	out := make([]SourceInfo, 0, len(p.order))
	for _, u := range p.order {
		s := p.sources[u]
		out = append(out, SourceInfo{URL: s.url, Scheme: s.scheme, FromEnv: s.fromEnv, LastFetch: s.lastFetch, LastError: s.lastErr, Count: counts[s.url]})
	}
	return out
}

// AddSource adds a free list and fetches it at the next tick.
func (p *Pool) AddSource(ctx context.Context, raw string) error {
	u, scheme, err := ParseSource(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", core.ErrInvalid, err)
	}
	p.mu.Lock()
	if p.sources[u] != nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: that list is already added", core.ErrInvalid)
	}
	if len(p.sources) >= maxSources {
		p.mu.Unlock()
		return fmt.Errorf("%w: at most %d lists", core.ErrInvalid, maxSources)
	}
	s := &source{url: u, scheme: scheme, added: p.o.Now(), force: true}
	p.sources[u] = s
	p.order = append(p.order, u)
	p.mu.Unlock()
	if p.o.Store != nil {
		return p.o.Store.PutProxySource(ctx, store.ProxySourceRow{URL: u, Scheme: scheme, AddedAt: s.added})
	}
	return nil
}

const maxSources = 50

// RemoveSource drops a list and every proxy it supplied (a job holding one
// keeps using it until the job ends). Lists from HYDRA_POOL_SOURCES cannot be
// removed here.
func (p *Pool) RemoveSource(ctx context.Context, raw string) error {
	u, _, err := ParseSource(raw)
	if err != nil {
		u = strings.TrimSpace(raw)
	}
	p.mu.Lock()
	s := p.sources[u]
	switch {
	case s == nil:
		p.mu.Unlock()
		return fmt.Errorf("%w: no such list", core.ErrNotFound)
	case s.fromEnv:
		p.mu.Unlock()
		return fmt.Errorf("%w: that list is set in HYDRA_POOL_SOURCES; remove it there", core.ErrInvalid)
	}
	delete(p.sources, u)
	for i, o := range p.order {
		if o == u {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	var ids []string
	for id, px := range p.proxies {
		if px.source == u {
			delete(p.proxies, id)
			ids = append(ids, id)
		}
	}
	p.signal()
	p.mu.Unlock()
	if p.o.Store == nil {
		return nil
	}
	return errors.Join(p.o.Store.DeleteProxySource(ctx, u), p.o.Store.DeleteProxies(ctx, ids))
}

// Refresh fetches every list now (at the next tick, which it brings forward).
func (p *Pool) Refresh() {
	p.mu.Lock()
	for _, s := range p.sources {
		s.force = true
	}
	p.signal() // under p.mu, like every caller
	p.mu.Unlock()
}

// RefreshSource fetches one list now, so proxies it could not add earlier
// (the pool was full, say, before its cap was raised) get another chance.
// An empty url refreshes every list.
func (p *Pool) RefreshSource(raw string) error {
	if strings.TrimSpace(raw) == "" {
		p.Refresh()
		return nil
	}
	u, _, err := ParseSource(raw)
	if err != nil {
		u = strings.TrimSpace(raw)
	}
	p.mu.Lock()
	s := p.sources[u]
	if s == nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: no such list", core.ErrNotFound)
	}
	s.force = true
	p.signal()
	p.mu.Unlock()
	return nil
}

/* --- proxies.txt ------------------------------------------------------ */

type fileSig struct {
	mod  time.Time
	size int64
	ok   bool
}

// reloadFile syncs the "file" source with proxies.txt when its mtime or
// size changed: new lines are added, removed lines leave the pool. The file
// is the user's own, so any address is allowed. A missing file empties the
// source.
func (p *Pool) reloadFile(ctx context.Context) {
	if p.o.File == "" {
		return
	}
	var sig fileSig
	fi, err := os.Stat(p.o.File)
	if err == nil {
		sig = fileSig{fi.ModTime(), fi.Size(), true}
	}
	p.mu.Lock()
	same := sig == p.fileSig
	p.mu.Unlock()
	if same {
		return
	}
	var res ListResult
	if sig.ok {
		f, err := os.Open(p.o.File)
		if err != nil {
			p.o.Log.Warn("proxies.txt", "err", err)
			return
		}
		res, err = ParseList(f, "", false)
		_ = f.Close()
		if err != nil {
			p.o.Log.Warn("proxies.txt not loaded", "err", err)
			p.mu.Lock()
			p.fileSig = sig
			p.mu.Unlock()
			return
		}
	}
	keep := map[string]bool{}
	for _, e := range res.Entries {
		keep[e.ID()] = true
	}
	p.mu.Lock()
	p.fileSig = sig
	c := p.add(res.Entries, SourceFile, p.o.Now())
	var gone []string
	for id, px := range p.proxies {
		if px.source == SourceFile && !keep[id] {
			delete(p.proxies, id)
			gone = append(gone, id)
		}
	}
	p.signal()
	p.mu.Unlock()
	if sig.ok || len(gone) > 0 {
		p.o.Log.Info("proxies.txt loaded", "added", c.Added, "removed", len(gone), "invalid", res.Invalid)
	}
	if len(gone) > 0 && p.o.Store != nil {
		if err := p.o.Store.DeleteProxies(ctx, gone); err != nil {
			p.o.Log.Warn("proxies.txt", "err", err)
		}
	}
}
