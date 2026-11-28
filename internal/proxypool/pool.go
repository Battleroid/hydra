// Package proxypool keeps a pool of (mostly free, mostly hostile) proxies and
// leases them to downloads.
//
// Proxies come from three places: free-list URLs fetched on a timer
// (HYDRA_POOL_SOURCES and lists added in the UI), a list pasted in the UI
// ("manual"), and /config/proxies.txt ("file"), reloaded when it changes. A
// bounded health checker tunnels to an HTTPS endpoint through each one, and
// every real download outcome feeds the same score (score.go), so the pool
// learns which proxies actually move bytes.
//
// A job leases proxies exclusively: Lease(n) hands out up to n distinct
// healthy proxies, best first with some randomness and a preference for
// proxies the same site has not seen lately. A Chooser spreads one job's
// pieces over its leases with at most PerProxy pieces in flight on each.
// Because leases are exclusive, that cap holds across jobs too.
package proxypool

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/store"
)

// Sources of a proxy that are not list URLs.
const (
	SourceManual = "manual"
	SourceFile   = "file"
)

// ErrNoProxies means no healthy proxy could be leased in time.
var ErrNoProxies = errors.New("no healthy proxy in the pool")

// Store is the persistence the pool needs (store.Store).
type Store interface {
	ProxyRows(ctx context.Context) ([]store.ProxyRow, error)
	PutProxies(ctx context.Context, rows []store.ProxyRow) error
	DeleteProxies(ctx context.Context, ids []string) error
	ProxySources(ctx context.Context) ([]store.ProxySourceRow, error)
	PutProxySource(ctx context.Context, r store.ProxySourceRow) error
	DeleteProxySource(ctx context.Context, url string) error
}

// Options configure a Pool. Zero values take the defaults shown.
type Options struct {
	Store   Store    // nil: memory only
	Sources []string // free lists from the environment (HYDRA_POOL_SOURCES)
	File    string   // proxies.txt path, "" for none

	CheckURL      string        // HTTPS target (config.DefaultPoolCheckURL)
	CheckInterval time.Duration // re-check healthy proxies this often (10m)
	CheckTimeout  time.Duration // per check (10s)
	MaxChecks     int           // checks in flight (32)
	Max           int           // pool size cap (2000)
	PerProxy      int           // pieces in flight per proxy (2)
	LeaseWait     time.Duration // how long Lease waits for a first healthy proxy (45s)

	SourceInterval time.Duration // free-list refresh (30m)
	SourceTimeout  time.Duration // per fetch (20s)
	FilePoll       time.Duration // proxies.txt mtime poll (5s)
	Tick           time.Duration // scheduler tick (1s)
	FlushEvery     time.Duration // stats write-behind (15s)

	// TLS is the client config for health checks (tests trust a local CA).
	TLS *tls.Config
	// SourceClient fetches free lists; nil = a direct client.
	SourceClient *http.Client
	Now          func() time.Time
	Log          *slog.Logger
}

func (o *Options) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.CheckInterval, 10*time.Minute)
	def(&o.CheckTimeout, 10*time.Second)
	def(&o.LeaseWait, 45*time.Second)
	def(&o.SourceInterval, 30*time.Minute)
	def(&o.SourceTimeout, 20*time.Second)
	def(&o.FilePoll, 5*time.Second)
	def(&o.Tick, time.Second)
	def(&o.FlushEvery, 15*time.Second)
	if o.CheckURL == "" {
		o.CheckURL = "https://www.gstatic.com/generate_204"
	}
	if o.MaxChecks <= 0 {
		o.MaxChecks = 32
	}
	if o.Max <= 0 {
		o.Max = 2000
	}
	if o.PerProxy <= 0 {
		o.PerProxy = 2
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default().With("pkg", "proxypool")
	}
	if o.SourceClient == nil {
		o.SourceClient = &http.Client{Timeout: o.SourceTimeout}
	}
}

// proxy is the live record. Every field is guarded by Pool.mu.
type proxy struct {
	Entry
	id       string
	source   string
	added    time.Time
	disabled bool

	state       State
	latency     time.Duration
	succ, fail  float64
	totalOK     int64
	totalFail   int64
	consec      int
	dlFail      bool // the current streak includes download failures
	tampered    bool // banned for intercepting TLS
	bps         float64
	lastErr     string
	decayAt     time.Time
	lastChecked time.Time
	lastOK      time.Time
	cooldown    time.Time
	deadSince   time.Time

	leases   int  // jobs holding it (0 or 1: leases are exclusive)
	checking bool // a health check is running
	force    bool // check at the next tick
	unban    bool // the queued check was asked for this proxy by name: it may lift a TLS ban
	dirty    bool // stats changed since the last flush
}

func (p *proxy) shownState() State {
	switch {
	case p.disabled:
		return StateDisabled
	case p.state == "":
		return StateUnchecked
	}
	return p.state
}

func (p *proxy) leasable(now time.Time) bool {
	return !p.disabled && p.leases == 0 && p.state == StateHealthy && p.Scheme != "" && !now.Before(p.cooldown)
}

// source is a free list.
type source struct {
	url       string
	scheme    string
	fromEnv   bool
	added     time.Time
	lastFetch time.Time
	lastErr   string
	fetching  bool
	force     bool
}

// Pool is the proxy pool. Create it with New, then Start it.
type Pool struct {
	o Options

	mu       sync.Mutex
	proxies  map[string]*proxy // by id
	sources  map[string]*source
	order    []string // source URLs in display order
	recent   map[string]map[string]time.Time
	tomb     map[string]time.Time // evicted list proxies kept out until then
	changed  chan struct{}        // closed and replaced when leasability may have changed
	checking int
	live     Live // the knobs SetLive changes while the pool runs

	fileSig fileSig

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// New loads the persisted pool. Nothing runs until Start.
func New(ctx context.Context, o Options) (*Pool, error) {
	o.defaults()
	p := &Pool{
		o: o, proxies: map[string]*proxy{}, sources: map[string]*source{},
		recent: map[string]map[string]time.Time{}, tomb: map[string]time.Time{},
		changed: make(chan struct{}),
		live:    Live{Enabled: true, PerProxy: o.PerProxy, Max: o.Max, CheckInterval: o.CheckInterval},
	}
	for _, raw := range o.Sources {
		u, scheme, err := ParseSource(raw)
		if err != nil {
			return nil, fmt.Errorf("HYDRA_POOL_SOURCES: %w", err)
		}
		if p.sources[u] == nil {
			p.sources[u] = &source{url: u, scheme: scheme, fromEnv: true, added: o.Now()}
			p.order = append(p.order, u)
		}
	}
	if o.Store == nil {
		return p, nil
	}
	rows, err := o.Store.ProxySources(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if s := p.sources[r.URL]; s != nil { // also in the environment
			s.lastFetch, s.lastErr = r.LastFetch, r.LastError
			continue
		}
		p.sources[r.URL] = &source{url: r.URL, scheme: r.Scheme, added: r.AddedAt, lastFetch: r.LastFetch, lastErr: r.LastError}
		p.order = append(p.order, r.URL)
	}
	prows, err := o.Store.ProxyRows(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range prows {
		px := fromRow(r)
		// A healthy verdict from a previous run is only trusted while fresh;
		// otherwise the proxy waits for a check before any job can lease it.
		if px.state == StateHealthy && o.Now().Sub(px.lastChecked) > o.CheckInterval && o.Now().Sub(px.lastOK) > o.CheckInterval {
			px.state = ""
		}
		p.proxies[px.id] = px
	}
	return p, nil
}

func fromRow(r store.ProxyRow) *proxy {
	px := &proxy{
		Entry: Entry{Scheme: r.Scheme, Host: r.Host, Port: r.Port, User: r.Username, Pass: r.Password},
		id:    r.ID, source: r.Source, added: r.AddedAt, disabled: r.Disabled, state: State(r.State),
		latency: time.Duration(r.LatencyMS) * time.Millisecond, succ: r.Succ, fail: r.Fail,
		totalOK: r.TotalOK, totalFail: r.TotalFail, consec: r.Consec, bps: r.BPS, lastErr: r.LastError,
		decayAt: r.DecayAt, lastChecked: r.LastChecked, lastOK: r.LastOK, cooldown: r.CooldownUntil, deadSince: r.DeadSince,
	}
	px.tampered = strings.HasPrefix(px.lastErr, tamperedErr)
	if px.id == "" {
		px.id = px.ID()
	}
	return px
}

func (px *proxy) row() store.ProxyRow {
	return store.ProxyRow{
		ID: px.id, Scheme: px.Scheme, Host: px.Host, Port: px.Port, Username: px.User, Password: px.Pass,
		Source: px.source, Disabled: px.disabled, State: string(px.state), LatencyMS: px.latency.Milliseconds(),
		Succ: px.succ, Fail: px.fail, TotalOK: px.totalOK, TotalFail: px.totalFail, Consec: px.consec, BPS: px.bps,
		LastError: px.lastErr, DecayAt: px.decayAt, LastChecked: px.lastChecked, LastOK: px.lastOK,
		CooldownUntil: px.cooldown, DeadSince: px.deadSince, AddedAt: px.added,
	}
}

// Live are the pool's settings that change while it runs (the settings
// page). Options give their starting values.
type Live struct {
	// Enabled false pauses list fetches and health checks. Running jobs keep
	// their leases; the queue stops opening new pool sessions.
	Enabled       bool
	PerProxy      int           // pieces in flight per proxy, for choosers built after the change
	Max           int           // pool size cap; lowering it drops nothing, only stops additions
	CheckInterval time.Duration // re-check healthy proxies this often
}

// SetLive applies new live settings. Zero numbers keep the current value.
func (p *Pool) SetLive(l Live) {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.live.Enabled
	p.live.Enabled = l.Enabled
	if l.PerProxy > 0 {
		p.live.PerProxy = l.PerProxy
	}
	if l.Max > 0 {
		if l.Max > p.live.Max {
			// Room for more: lists that were cut short by the old cap are
			// fetched again now rather than at their next timer.
			for _, s := range p.sources {
				s.force = true
			}
		}
		p.live.Max = l.Max
	}
	if l.CheckInterval > 0 {
		p.live.CheckInterval = l.CheckInterval
	}
	if was != l.Enabled {
		state := "paused: no list fetches or health checks until it is switched on"
		if l.Enabled {
			state = "running again"
		}
		p.o.Log.Info("proxy pool " + state)
	}
	p.signal()
}

// LiveSettings returns the live settings.
func (p *Pool) LiveSettings() Live {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live
}

func (p *Pool) enabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live.Enabled
}

// Start runs the scheduler (health checks, list refreshes, proxies.txt
// reloads, eviction, stats flushing) until ctx ends or Close.
func (p *Pool) Start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)
	p.reloadFile(ctx)
	p.wg.Go(func() { p.loop(ctx) })
}

// Close stops the scheduler and writes outstanding stats.
func (p *Pool) Close() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
	p.flush(context.Background())
}

func (p *Pool) loop(ctx context.Context) {
	tick := time.NewTicker(p.o.Tick)
	defer tick.Stop()
	lastFlush, lastFile := p.o.Now(), p.o.Now()
	for {
		now := p.o.Now()
		if p.enabled() {
			p.scheduleChecks(ctx, now)
			p.scheduleSources(ctx, now)
		}
		p.evict(ctx, now)
		if now.Sub(lastFile) >= p.o.FilePoll {
			p.reloadFile(ctx)
			lastFile = now
		}
		if now.Sub(lastFlush) >= p.o.FlushEvery {
			p.flush(ctx)
			lastFlush = now
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// signal wakes Lease waiters. Caller holds p.mu.
func (p *Pool) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

/* --- adding and removing ---------------------------------------------- */

// add merges entries from one source. Caller holds p.mu. A proxy already
// in the pool keeps its record; a hand-entered source (manual, file) takes
// over one that came from a list, and an explicit scheme fills in one that
// was waiting for detection.
func (p *Pool) add(entries []Entry, src string, now time.Time) AddResult {
	var c AddResult
	for _, e := range entries {
		id := e.ID()
		if px := p.proxies[id]; px != nil {
			c.Duplicate++
			if px.Scheme == "" && e.Scheme != "" {
				px.Scheme, px.dirty = e.Scheme, true
			}
			if (src == SourceManual || src == SourceFile) && px.source != SourceManual && px.source != SourceFile {
				px.source, px.dirty = src, true
			}
			continue
		}
		if until, ok := p.tomb[id]; ok && now.Before(until) && src != SourceManual && src != SourceFile {
			c.Skipped++
			continue
		}
		if len(p.proxies) >= p.live.Max && !p.makeRoom() {
			c.Skipped++
			continue
		}
		p.proxies[id] = &proxy{Entry: e, id: id, source: src, added: now, dirty: true}
		c.Added++
	}
	return c
}

// makeRoom evicts the worst dead list proxy, if any. A proxy banned for TLS
// interception is never evicted: its row is what keeps the ban. Caller holds
// p.mu.
func (p *Pool) makeRoom() bool {
	var worst *proxy
	for _, px := range p.proxies {
		if px.state != StateDead || px.tampered || px.leases > 0 || px.source == SourceManual || px.source == SourceFile {
			continue
		}
		if worst == nil || px.deadSince.Before(worst.deadSince) {
			worst = px
		}
	}
	if worst == nil {
		return false
	}
	// Kept out for a day so the list being added does not put it straight back.
	p.tomb[worst.id] = p.o.Now().Add(24 * time.Hour)
	p.dropLocked(worst.id)
	return true
}

// dropLocked removes a proxy from memory and queues the row deletion.
func (p *Pool) dropLocked(id string) {
	delete(p.proxies, id)
	if p.o.Store != nil {
		go func() { _ = p.o.Store.DeleteProxies(context.Background(), []string{id}) }()
	}
}

// evict drops list proxies that have been dead for deadEvictAfter, and
// keeps them out of the pool for a day so the next list fetch does not just
// add them back.
func (p *Pool) evict(ctx context.Context, now time.Time) {
	p.mu.Lock()
	var ids []string
	for id, px := range p.proxies {
		if px.state == StateDead && px.leases == 0 && !px.deadSince.IsZero() && now.Sub(px.deadSince) >= deadEvictAfter &&
			px.source != SourceManual && px.source != SourceFile && !px.tampered { // a banned proxy's row is its ban
			delete(p.proxies, id)
			p.tomb[id] = now.Add(24 * time.Hour)
			ids = append(ids, id)
		}
	}
	for id, until := range p.tomb {
		if now.After(until) {
			delete(p.tomb, id)
		}
	}
	for key, m := range p.recent {
		for id, at := range m {
			if now.Sub(at) > recentWindow {
				delete(m, id)
			}
		}
		if len(m) == 0 {
			delete(p.recent, key)
		}
	}
	p.mu.Unlock()
	if len(ids) > 0 && p.o.Store != nil {
		if err := p.o.Store.DeleteProxies(ctx, ids); err != nil {
			p.o.Log.Warn("evict proxies", "err", err)
		}
	}
}

// flush writes the stats that changed since the last flush.
func (p *Pool) flush(ctx context.Context) {
	if p.o.Store == nil {
		return
	}
	p.mu.Lock()
	var rows []store.ProxyRow
	for _, px := range p.proxies {
		if px.dirty {
			rows = append(rows, px.row())
			px.dirty = false
		}
	}
	p.mu.Unlock()
	if err := p.o.Store.PutProxies(ctx, rows); err != nil {
		p.o.Log.Warn("save proxy stats", "err", err)
		p.mu.Lock()
		for _, r := range rows {
			if px := p.proxies[r.ID]; px != nil {
				px.dirty = true
			}
		}
		p.mu.Unlock()
	}
}

/* --- leasing ---------------------------------------------------------- */

// recentWindow is how long a site remembers which proxies it saw.
const recentWindow = 15 * time.Minute

// Lease is one proxy held by one job until Release.
type Lease struct {
	p    *Pool
	px   *proxy
	url  string
	addr string

	mu       sync.Mutex
	released bool
}

// URL is the proxy URL with credentials, for clients. Never log it.
func (l *Lease) URL() string { return l.url }

// Addr is host:port, safe to log.
func (l *Lease) Addr() string { return l.addr }

// Report feeds one outcome through this proxy into its score: ok with the
// bytes it moved and how long that took, or the failing HTTP status (0 for
// a connection or content failure, StatusCanceled for no verdict).
func (l *Lease) Report(ok bool, bytes int64, dur time.Duration, status int) {
	l.ReportErr(ok, bytes, dur, status, "")
}

// ReportErr is Report with a message for the proxy's last error.
func (l *Lease) ReportErr(ok bool, bytes int64, dur time.Duration, status int, msg string) {
	if msg == "" && status == StatusTampered {
		msg = "certificate check failed through the proxy"
	}
	if msg == "" && !ok {
		msg = fmt.Sprintf("download failed (HTTP %d)", status)
		if status == 0 {
			msg = "download failed through the proxy"
		}
	}
	p := l.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proxies[l.px.id] != l.px {
		return // deleted meanwhile
	}
	l.px.record(p.o.Now(), ok, bytes, dur, 0, status, msg, false)
}

// Release returns the proxy to the pool. It is safe to call more than once.
func (l *Lease) Release() {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return
	}
	l.released = true
	l.mu.Unlock()
	p := l.p
	p.mu.Lock()
	if l.px.leases > 0 {
		l.px.leases--
	}
	p.signal()
	p.mu.Unlock()
}

// Lease hands out up to n distinct healthy proxies, best first with some
// randomness; key (the site's host) steers away from proxies that site saw
// in the last few minutes. It waits up to Options.LeaseWait for the first
// one while proxies are still being checked or are held by other jobs, and
// returns ErrNoProxies if none turns up.
func (p *Pool) Lease(ctx context.Context, n int, key string) ([]*Lease, error) {
	if n <= 0 {
		n = 1
	}
	deadline := time.NewTimer(p.o.LeaseWait)
	defer deadline.Stop()
	for {
		p.mu.Lock()
		got := p.pickLocked(n, key, nil)
		pending := p.mayFreeUpLocked()
		ch := p.changed
		p.mu.Unlock()
		if len(got) > 0 {
			return got, nil
		}
		if !pending {
			return nil, ErrNoProxies
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("%w (waited %s)", ErrNoProxies, p.o.LeaseWait)
		case <-ch:
		case <-time.After(p.o.Tick):
		}
	}
}

// mayFreeUpLocked: something could become leasable soon (a check pending or
// running, a proxy held by a job, a cooldown about to end).
func (p *Pool) mayFreeUpLocked() bool {
	for _, px := range p.proxies {
		if px.disabled {
			continue
		}
		if px.state == "" || px.checking || px.force || px.leases > 0 || px.state == StateCooling {
			return true
		}
	}
	return false
}

// pickLocked chooses and leases up to n proxies. Caller holds p.mu.
func (p *Pool) pickLocked(n int, key string, exclude map[string]bool) []*Lease {
	now := p.o.Now()
	type cand struct {
		px *proxy
		w  float64
	}
	seen := p.recent[key]
	var cands []cand
	for _, px := range p.proxies {
		if !px.leasable(now) || exclude[px.id] {
			continue
		}
		w := px.score() * (0.85 + 0.3*rand.Float64()) // #nosec G404 -- load spreading, not security
		if _, ok := seen[px.id]; ok {
			w *= 0.7
		}
		cands = append(cands, cand{px, w})
	}
	slices.SortFunc(cands, func(a, b cand) int {
		switch {
		case a.w > b.w:
			return -1
		case a.w < b.w:
			return 1
		}
		return strings.Compare(a.px.id, b.px.id)
	})
	if len(cands) > n {
		cands = cands[:n]
	}
	out := make([]*Lease, 0, len(cands))
	for _, c := range cands {
		c.px.leases++
		if key != "" {
			if p.recent[key] == nil {
				p.recent[key] = map[string]time.Time{}
			}
			p.recent[key][c.px.id] = now
		}
		out = append(out, &Lease{p: p, px: c.px, url: c.px.URL(""), addr: c.px.Addr()})
	}
	return out
}

/* --- views for the UI ------------------------------------------------- */

// Info is a proxy's public record (no credentials).
type Info struct {
	ID, Scheme, Addr, Source string
	Auth                     bool
	State                    State
	Latency                  time.Duration
	Score                    float64
	Successes, Failures      int64
	BytesPerSec              float64
	InUse                    int
	LastError                string
	LastChecked, Cooldown    time.Time
}

// Stats counts proxies by state.
type Stats struct {
	Total, Healthy, Cooling, Dead, Unchecked, Disabled, InUse int
}

// SourceInfo is a free list's status.
type SourceInfo struct {
	URL, Scheme string
	FromEnv     bool
	LastFetch   time.Time
	LastError   string
	Count       int
}

// AddResult is what adding a batch of proxies did.
type AddResult struct {
	Added, Duplicate, Invalid int
	Skipped                   int // the pool was full, or the proxy was evicted lately
}

// List returns every proxy, best score first.
func (p *Pool) List() []Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Info, 0, len(p.proxies))
	for _, px := range p.proxies {
		out = append(out, Info{
			ID: px.id, Scheme: px.Scheme, Addr: px.Addr(), Source: px.source, Auth: px.User != "",
			State: px.shownState(), Latency: px.latency, Score: px.score(), Successes: px.totalOK, Failures: px.totalFail,
			BytesPerSec: px.bps, InUse: px.leases, LastError: px.lastErr, LastChecked: px.lastChecked, Cooldown: px.cooldown,
		})
	}
	slices.SortFunc(out, func(a, b Info) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return strings.Compare(a.Addr, b.Addr)
	})
	return out
}

// Stats counts the pool.
func (p *Pool) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	var s Stats
	for _, px := range p.proxies {
		s.Total++
		switch px.shownState() {
		case StateHealthy:
			s.Healthy++
		case StateCooling:
			s.Cooling++
		case StateDead:
			s.Dead++
		case StateUnchecked:
			s.Unchecked++
		case StateDisabled:
			s.Disabled++
		}
		if px.leases > 0 {
			s.InUse++
		}
	}
	return s
}

// AddText adds pasted proxies, one per line, to the manual source.
func (p *Pool) AddText(text string) (AddResult, error) {
	res, err := ParseList(strings.NewReader(text), "", false)
	if err != nil {
		return AddResult{}, fmt.Errorf("%w: %v", core.ErrInvalid, err)
	}
	p.mu.Lock()
	c := p.add(res.Entries, SourceManual, p.o.Now())
	p.mu.Unlock()
	c.Invalid += res.Invalid
	return c, nil
}

// Delete removes proxies by id.
func (p *Pool) Delete(ctx context.Context, ids []string) error {
	p.mu.Lock()
	var gone []string
	for _, id := range ids {
		if p.proxies[id] == nil {
			p.mu.Unlock()
			return fmt.Errorf("%w: proxy %s", core.ErrNotFound, id)
		}
	}
	for _, id := range ids {
		delete(p.proxies, id)
		gone = append(gone, id)
	}
	p.mu.Unlock()
	if p.o.Store != nil {
		return p.o.Store.DeleteProxies(ctx, gone)
	}
	return nil
}

// SetDisabled keeps a proxy out of leases (and checks) until re-enabled.
func (p *Pool) SetDisabled(id string, disabled bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	px := p.proxies[id]
	if px == nil {
		return fmt.Errorf("%w: proxy %s", core.ErrNotFound, id)
	}
	px.disabled, px.dirty = disabled, true
	if !disabled {
		px.force = true
	}
	p.signal()
	return nil
}

// Check queues health checks now; no ids means every proxy.
func (p *Pool) Check(ids []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(ids) == 0 {
		for _, px := range p.proxies {
			if !px.disabled && !px.tampered { // "check all" never lifts a ban
				px.force = true
			}
		}
		return nil
	}
	for _, id := range ids {
		if p.proxies[id] == nil {
			return fmt.Errorf("%w: proxy %s", core.ErrNotFound, id)
		}
	}
	for _, id := range ids {
		px := p.proxies[id]
		px.force = true
		px.unban = px.tampered
	}
	return nil
}
