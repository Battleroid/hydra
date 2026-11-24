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
// media.ProxyChooser (and media.Penalizer):
//
//   - Pick hands out the least busy proxy with a free slot (at most PerProxy
//     pieces in flight each), then the least used one, avoiding the proxy the
//     piece's last try used.
//   - A proxy that fails retireAfter times in a row is retired for the job
//     and released.
//   - While it holds fewer proxies than it wants (a short lease, or after a
//     retirement) it tops up from the pool; with none left it waits up to
//     the pool's LeaseWait for one before Pick fails.
//   - With Mix, the job's own route is one more slot (media.DirectCarrier)
//     with the same per-proxy limit. It is never retired and its tries feed
//     no proxy score; like any slot it takes the next piece as soon as it is
//     free, so a fast direct link carries more of the file.
type Chooser struct {
	p        *Pool
	key      string
	perProxy int
	width    int // pieces in flight, fixed when built
	want     int // proxies to hold; 0 = no top-ups
	logf     func(level, msg string)

	mu         sync.Mutex
	changed    chan struct{}
	slots      []*slot
	last       map[int]*slot
	closed     bool
	lastTop    time.Time
	emptySince time.Time
}

type slot struct {
	l        *Lease // nil: the direct slot
	inflight int
	picks    int // tries handed out, to rotate between equally idle proxies
	streak   int
	retired  bool
	released bool
}

// ChooserOptions configure NewChooser.
type ChooserOptions struct {
	// Want is how many proxies the job should hold; the chooser tops up to it
	// from the pool. 0 means as many as it was given. NoTopUp holds it to
	// exactly the given leases (single mode: the link may be tied to that
	// one proxy's address).
	Want    int
	NoTopUp bool
	// Mix adds the job's own route as one more slot (direct mix).
	Mix bool
	// PerProxy is the pieces in flight per slot; 0 takes the pool's.
	PerProxy int
	Logf     func(level, msg string)
}

// NewChooser builds a chooser over leases (best first, as Lease returns
// them). key is the site host, for top-ups. The chooser owns the leases:
// Close releases them.
func (p *Pool) NewChooser(leases []*Lease, key string, o ChooserOptions) *Chooser {
	if o.Logf == nil {
		o.Logf = func(string, string) {}
	}
	want := max(o.Want, len(leases))
	if o.NoTopUp {
		want = 0
	}
	p.mu.Lock()
	perProxy := p.live.PerProxy
	p.mu.Unlock()
	if o.PerProxy > 0 {
		perProxy = o.PerProxy
	}
	c := &Chooser{p: p, key: key, perProxy: perProxy, width: max(len(leases), 1) * perProxy,
		want: want, logf: o.Logf, changed: make(chan struct{}), last: map[int]*slot{}}
	for _, l := range leases {
		c.slots = append(c.slots, &slot{l: l})
	}
	if o.Mix {
		c.slots = append(c.slots, &slot{})
		c.width = (len(leases) + 1) * perProxy
	}
	return c
}

func (s *slot) direct() bool { return s.l == nil }

// DirectShare is how many tries the direct slot carried (Mix), for logs.
func (c *Chooser) DirectShare() (tries int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.slots {
		if s.direct() {
			return s.picks
		}
	}
	return 0
}

// Width is how many pieces may be in flight: leases × per-proxy limit.
func (c *Chooser) Width() int { return c.width }

// Addrs lists the proxies in use (host:port), for logs.
func (c *Chooser) Addrs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, s := range c.slots {
		if !s.retired && !s.direct() {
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
		if c.proxiesLocked() < c.want {
			c.topUpLocked()
			live = c.liveLocked()
		}
		if len(live) == 0 {
			now := time.Now()
			if c.emptySince.IsZero() {
				c.emptySince = now
			}
			if c.want == 0 || now.Sub(c.emptySince) >= c.p.o.LeaseWait {
				c.mu.Unlock()
				return "", nil, fmt.Errorf("%w: %s", ErrNoProxies, errNoneLeft)
			}
		} else {
			c.emptySince = time.Time{}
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
			if best.direct() {
				return "", report, nil // media.DirectCarrier
			}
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

// proxiesLocked counts the live proxy slots (not the direct one).
func (c *Chooser) proxiesLocked() int {
	n := 0
	for _, s := range c.slots {
		if !s.retired && !s.direct() {
			n++
		}
	}
	return n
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

// topUpLocked leases more proxies without waiting, at most every
// topUpEvery. Caller holds c.mu (the pool lock nests inside it).
func (c *Chooser) topUpLocked() {
	now := time.Now()
	if now.Sub(c.lastTop) < topUpEvery {
		return
	}
	c.lastTop = now
	exclude := map[string]bool{}
	for _, s := range c.slots {
		if !s.direct() {
			exclude[s.l.px.id] = true
		}
	}
	c.p.mu.Lock()
	got := c.p.pickLocked(c.want-c.proxiesLocked(), c.key, exclude)
	c.p.mu.Unlock()
	for _, l := range got {
		c.slots = append(c.slots, &slot{l: l})
		c.logf("info", "proxy pool: added "+l.Addr()+" to this job")
	}
}

// reporter returns the once-only report func for one try.
func (c *Chooser) reporter(s *slot, start time.Time) func(bool, int64, int) {
	var once sync.Once
	if s.direct() { // no proxy to score
		return func(bool, int64, int) {
			once.Do(func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				s.inflight--
				c.signal()
			})
		}
	}
	return func(ok bool, bytes int64, status int) {
		once.Do(func() {
			s.l.Report(ok, bytes, time.Since(start), status)
			c.mu.Lock()
			defer c.mu.Unlock()
			s.inflight--
			switch {
			case ok:
				s.streak = 0
			case status == StatusTampered:
				c.banLocked(s)
			case status != StatusCanceled && proxyFault(status):
				c.strikeLocked(s)
			}
			c.releaseRetiredLocked(s)
			c.signal()
		})
	}
}

// Penalize implements media.Penalizer: a try that reported no verdict (a
// refusal) turned out to be the proxy's fault after all.
func (c *Chooser) Penalize(proxyURL string, status int) {
	c.mu.Lock()
	var s *slot
	for _, x := range c.slots {
		if !x.direct() && x.l.URL() == proxyURL {
			s = x
		}
	}
	c.mu.Unlock()
	if s == nil {
		return
	}
	msg := fmt.Sprintf("refused a piece (HTTP %d) that another proxy fetched", status)
	if status == StatusTampered {
		msg = "certificate check failed on a host that verified through other routes"
	}
	s.l.ReportErr(false, 0, 0, status, msg)
	c.mu.Lock()
	defer c.mu.Unlock()
	if status == StatusTampered {
		c.banLocked(s)
	} else {
		c.strikeLocked(s)
	}
	c.releaseRetiredLocked(s)
	c.signal()
}

// banLocked drops a proxy that intercepts TLS from the job at once; the pool
// has already marked it dead. Logged once per job and proxy.
func (c *Chooser) banLocked(s *slot) {
	if s.retired {
		return
	}
	s.retired = true
	c.logf("warn", "proxy pool: "+s.l.Addr()+" intercepts TLS (certificate check failed); banned from the pool")
}

func (c *Chooser) strikeLocked(s *slot) {
	s.streak++
	if s.streak >= retireAfter && !s.retired {
		s.retired = true
		c.logf("warn", fmt.Sprintf("proxy pool: %s failed %d times in a row; this job stops using it", s.l.Addr(), s.streak))
	}
}

func (c *Chooser) releaseRetiredLocked(s *slot) {
	if s.retired && s.inflight == 0 && !s.released && !s.direct() {
		s.released = true
		s.l.Release()
	}
}

// Close releases every lease the chooser holds. Picks waiting on it fail.
func (c *Chooser) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, s := range c.slots {
		if !s.released && !s.direct() {
			s.released = true
			s.l.Release()
		}
	}
	c.signal()
}
