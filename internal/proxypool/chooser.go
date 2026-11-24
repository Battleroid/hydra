package proxypool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	retireAfter  = 3               // failures in a row before a job stops using a proxy
	topUpEvery   = 2 * time.Second // how often a short-handed job asks the pool for more
	errNoneLeft  = "every proxy leased for this job has failed and the pool has no replacement"
	closedChoose = "the job's proxies were released"
)

// Chooser spreads one job's pieces over its leases. It implements
// media.ProxyChooser: Pick picks the least busy proxy with a free slot (at
// most PerProxy pieces in flight each), then the least used, avoiding the
// proxy a piece's last try used. A proxy that fails retireAfter times in a row is retired for the job
// and released, and the chooser tops up from the pool to keep its width.
type Chooser struct {
	p        *Pool
	key      string
	perProxy int
	target   int
	logf     func(level, msg string)

	mu      sync.Mutex
	changed chan struct{}
	slots   []*slot
	last    map[int]*slot
	closed  bool
	lastTop time.Time
}

type slot struct {
	l        *Lease
	inflight int
	picks    int // tries handed out, to rotate between equally idle proxies
	streak   int
	retired  bool
	released bool
}

// NewChooser builds a chooser over leases (best first, as Lease returns
// them). key is the site host, for top-ups. The chooser owns the leases:
// Close releases them.
func (p *Pool) NewChooser(leases []*Lease, key string, logf func(level, msg string)) *Chooser {
	if logf == nil {
		logf = func(string, string) {}
	}
	c := &Chooser{p: p, key: key, perProxy: p.o.PerProxy, target: len(leases), logf: logf,
		changed: make(chan struct{}), last: map[int]*slot{}}
	for _, l := range leases {
		c.slots = append(c.slots, &slot{l: l})
	}
	return c
}

// Width is how many pieces may be in flight: leases × per-proxy limit.
func (c *Chooser) Width() int { return max(c.target, 1) * c.perProxy }

// Addrs lists the proxies in use (host:port), for logs.
func (c *Chooser) Addrs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, s := range c.slots {
		if !s.retired {
			out = append(out, s.l.Addr())
		}
	}
	return out
}

func (c *Chooser) signal() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Pick implements media.ProxyChooser.
func (c *Chooser) Pick(ctx context.Context, piece, attempt int) (string, func(ok bool, bytes int64, status int), error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return "", nil, errors.New(closedChoose)
		}
		live := c.liveLocked()
		if len(live) < c.target {
			c.topUpLocked()
			live = c.liveLocked()
		}
		if len(live) == 0 {
			c.mu.Unlock()
			return "", nil, fmt.Errorf("%w: %s", ErrNoProxies, errNoneLeft)
		}
		prev := c.last[piece]
		var best *slot
		for _, s := range live {
			if s.inflight >= c.perProxy || (attempt > 0 && s == prev && len(live) > 1) {
				continue
			}
			if best == nil || s.inflight < best.inflight || (s.inflight == best.inflight && s.picks < best.picks) {
				best = s
			}
		}
		if best != nil {
			best.inflight++
			best.picks++
			c.last[piece] = best
			report := c.reporter(best, time.Now())
			c.mu.Unlock()
			return best.l.URL(), report, nil
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-ch:
		case <-time.After(topUpEvery): // a top-up may now be possible
		}
	}
}

func (c *Chooser) liveLocked() []*slot {
	var out []*slot
	for _, s := range c.slots {
		if !s.retired {
			out = append(out, s)
		}
	}
	return out
}

// topUpLocked leases one more proxy without waiting, at most every
// topUpEvery. Caller holds c.mu (the pool lock nests inside it).
func (c *Chooser) topUpLocked() {
	now := time.Now()
	if now.Sub(c.lastTop) < topUpEvery {
		return
	}
	c.lastTop = now
	exclude := map[string]bool{}
	for _, s := range c.slots {
		exclude[s.l.px.id] = true
	}
	c.p.mu.Lock()
	got := c.p.pickLocked(1, c.key, exclude)
	c.p.mu.Unlock()
	for _, l := range got {
		c.slots = append(c.slots, &slot{l: l})
		c.logf("info", "proxy pool: added "+l.Addr()+" to this job")
	}
}

// reporter returns the once-only report func for one try.
func (c *Chooser) reporter(s *slot, start time.Time) func(bool, int64, int) {
	var once sync.Once
	return func(ok bool, bytes int64, status int) {
		once.Do(func() {
			s.l.Report(ok, bytes, time.Since(start), status)
			c.mu.Lock()
			defer c.mu.Unlock()
			s.inflight--
			switch {
			case ok:
				s.streak = 0
			case status != StatusCanceled && proxyFault(status):
				s.streak++
				if s.streak >= retireAfter && !s.retired {
					s.retired = true
					c.logf("warn", fmt.Sprintf("proxy pool: %s failed %d times in a row; this job stops using it", s.l.Addr(), s.streak))
				}
			}
			if s.retired && s.inflight == 0 && !s.released {
				s.released = true
				s.l.Release()
			}
			c.signal()
		})
	}
}

// Close releases every lease the chooser holds. Picks waiting on it fail.
func (c *Chooser) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, s := range c.slots {
		if !s.released {
			s.released = true
			s.l.Release()
		}
	}
	c.signal()
}
