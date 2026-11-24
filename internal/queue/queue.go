// Package queue schedules and runs download jobs.
//
// A job is: route (pick a rule) → resolve (extract a verified media URL from
// the page) → render the destination → download. Signed media URLs expire, so
// every attempt resolves again from the page URL, and an expiry-looking HTTP
// failure mid-download triggers one immediate re-resolve.
package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/web"
)

/* ------------------------------------------------------------------ */
/* collaborators (adapted in cmd/hydra)                                */
/* ------------------------------------------------------------------ */

// Route is the router's answer for a page, before extraction.
type Route struct {
	Rule  string
	Proxy string
	// Pool is the proxy-pool mode with the global default applied:
	// "" or PoolOff, PoolSingle, PoolSpread.
	Pool string
	// Direct is whether the pool job may use the job's own route (direct,
	// or the rule's proxy): DirectNever (or ""), DirectFallback, DirectMix.
	Direct    string
	Overwrite string
	Quality   *core.Quality
	// Render produces the destination path relative to the library root,
	// given the media facts known after extraction (ext, height, ...).
	Render func(extra map[string]string) (string, error)
}

// Router picks a rule for a page.
type Router func(pageURL *url.URL, title string, vars map[string]string) (*Route, error)

// Resolver extracts one downloadable thing from a request.
type Resolver func(ctx context.Context, req core.Request, proxy string, q core.Quality, logf func(level, msg string)) (*core.Resolved, error)

// Sink receives a running download's progress and log lines.
type Sink interface {
	Progress(core.Progress)
	Log(level, msg string)
}

// DownloadInput is everything a download needs.
type DownloadInput struct {
	Resolved  *core.Resolved
	RelPath   string // destination relative to the library root, with extension
	Overwrite string
	Proxy     string // single mode: the session's proxy
	Quality   core.Quality
	SkipAds   bool
	PoolMode  string      // "" (off), PoolSingle or PoolSpread
	Pool      PoolSession // the attempt's pool session, nil when off
}

// Proxy pool modes (router.Pool*). PoolDirect is the queue's own: a session
// with no proxies whose pieces go over the job's own route, so a download
// that falls back from the pool keeps the finished parts it recorded.
const (
	PoolOff    = "off"
	PoolSingle = "single"
	PoolSpread = "spread"
	PoolDirect = "direct"
)

// Direct-connection modes (router.Direct*).
const (
	DirectNever    = "never"
	DirectFallback = "fallback"
	DirectMix      = "mix"
)

// ErrPoolOff is returned (wrapped, with the reason) by a PoolOpener whose
// pool is switched off: the job goes direct, ignoring its pool: rule.
var ErrPoolOff = errors.New("the proxy pool is off")

// PoolSession is one attempt's hold on the proxy pool. The queue opens it
// before resolving and closes it when the attempt ends, however it ends
// (success, failure, cancel, delete), so no lease outlives its attempt.
type PoolSession interface {
	// Proxy is the proxy resolve and download go through in single mode;
	// "" keeps the route's own (spread resolves direct or via the rule's
	// proxy, then spreads only the download's pieces).
	Proxy() string
	// Scrub removes the session's proxy credentials from a message.
	Scrub(msg string) string
	// Close releases the proxies. err is how the attempt ended.
	Close(err error)
}

// PoolOpener opens a session for a job attempt in mode single, spread or
// direct; direct is the route's direct-connection mode. An opener may answer
// a pool mode with a direct session (fallback, nothing to lease), or with
// ErrPoolOff.
type PoolOpener func(ctx context.Context, jobID, host, mode, direct string, logf func(level, msg string)) (PoolSession, error)

// DownloadResult is a finished download.
type DownloadResult struct {
	RelPath string // final path (may differ from the request after a rename)
	Size    int64
	Skipped bool
}

// Download is one running download.
type Download interface {
	Run(ctx context.Context) (DownloadResult, error)
	Pause()
	Resume()
}

// Downloader starts downloads.
type Downloader func(jobID string, in DownloadInput, sink Sink) Download

// PieceMaps is a download's piece map (media.Job.Pieces): live while it
// runs, final after.
type PieceMaps interface {
	Snapshot() *core.PieceMap
	Piece(track, i int) (core.PieceInfo, bool)
}

// keptPieceMaps is how many finished jobs' piece maps stay in memory.
const keptPieceMaps = 64

/* ------------------------------------------------------------------ */
/* manager                                                             */
/* ------------------------------------------------------------------ */

// Options configures a Manager.
type Options struct {
	Store      *store.Store
	Router     Router
	Resolve    Resolver
	Download   Downloader
	RemoveFile func(rel string) error // deletes a library file (Delete with removeFile)
	// DiscardWork drops what a failed attempt kept for resuming (the media work
	// folder); Delete calls it for a job that is not running.
	DiscardWork func(j *core.Job)

	// IsExpired reports whether a download error means the media URL went
	// stale (401/403/404/410), so re-resolving from the page may fix it.
	IsExpired func(error) bool
	// IsPermanent reports errors that retrying cannot fix (DRM, no media).
	IsPermanent func(error) bool
	// Pool opens proxy-pool sessions; nil means pool modes fail the job.
	Pool PoolOpener
	// IsIPBound reports a spread download refused because the media link is
	// tied to the address that resolved it; the attempt falls back to single.
	IsIPBound func(error) bool
	// IsProxyFailure reports a single-mode failure that the pool proxy
	// explains (it died, or nothing could replace it). With a direct mode
	// other than never the attempt re-resolves direct and resumes.
	IsProxyFailure func(error) bool

	Concurrency int             // global workers, default 3
	PerHost     int             // per page host, default 2
	MaxAttempts int             // per run of a job, default 3
	Backoff     []time.Duration // between attempts, default 10s, 1m, 5m
	Quality     core.Quality    // global default
	SkipAds     bool
	Logf        func(format string, args ...any)
}

// Manager implements web.Jobs.
type Manager struct {
	o Options

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}

	mu       sync.Mutex
	pending  []string // queued job ids, FIFO
	active   map[string]*run
	perHost  map[string]int
	progress map[string]core.Progress

	bus  *broker
	logs *logWriter

	// ipBound remembers hosts whose links turned out IP-bound, so their
	// next spread jobs start in single mode. Guarded by mu.
	ipBound map[string]time.Time

	// pieceMaps are the latest download's piece map per job (kept for the
	// last keptPieceMaps jobs, in pieceOrder). Guarded by mu.
	pieceMaps  map[string]PieceMaps
	pieceOrder []string
}

// ipBoundMemory is how long a host stays marked IP-bound.
const ipBoundMemory = 6 * time.Hour

// run is one job's live execution.
type run struct {
	id     string
	host   string
	cancel context.CancelCauseFunc
	mu     sync.Mutex
	dl     Download
	paused bool
}

var (
	errCanceledByUser = errors.New("canceled")
	errDeleted        = errors.New("deleted")
)

// New builds a manager. Call Start to begin scheduling.
func New(o Options) *Manager {
	if o.Concurrency <= 0 {
		o.Concurrency = 3
	}
	if o.PerHost <= 0 {
		o.PerHost = 2
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if len(o.Backoff) == 0 {
		o.Backoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
	}
	if o.IsExpired == nil {
		o.IsExpired = func(error) bool { return false }
	}
	if o.IsPermanent == nil {
		o.IsPermanent = func(error) bool { return false }
	}
	if o.IsIPBound == nil {
		o.IsIPBound = func(error) bool { return false }
	}
	if o.IsProxyFailure == nil {
		o.IsProxyFailure = func(error) bool { return false }
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		o: o, ctx: ctx, cancel: cancel,
		wake:     make(chan struct{}, 1),
		active:   map[string]*run{},
		perHost:  map[string]int{},
		progress: map[string]core.Progress{},
		bus:      newBroker(),
		ipBound:  map[string]time.Time{},

		pieceMaps: map[string]PieceMaps{},
	}
	m.logs = newLogWriter(o.Store, m.bus, o.Logf)
	return m
}

// Start recovers persisted jobs and starts the scheduler. Jobs that were
// running when the process stopped go back to the queue.
func (m *Manager) Start(ctx context.Context) error {
	jobs, err := m.o.Store.JobsByStatus(ctx, core.StatusQueued, core.StatusResolving, core.StatusDownloading, core.StatusMuxing, core.StatusPaused)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for i := range jobs {
		j := &jobs[i]
		// Running jobs go back to the queue. A download that was held paused
		// lost its partial data with the process, so it stays paused and
		// starts over when resumed.
		if j.Status.Active() {
			j.Status = core.StatusQueued
			j.Progress = core.Progress{}
			j.UpdatedAt = time.Now().UTC()
			if err := m.o.Store.PutJob(ctx, j); err != nil {
				m.mu.Unlock()
				return err
			}
		}
		if j.Status == core.StatusQueued {
			m.pending = append(m.pending, j.ID)
		}
	}
	m.mu.Unlock()
	m.logs.start(m.ctx)
	m.wg.Add(1)
	go m.loop()
	m.kick()
	return nil
}

// Close stops scheduling and cancels running jobs (they are recovered as
// queued on the next start).
func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock()
	for _, r := range m.active {
		r.cancel(context.Canceled)
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.logs.flush()
}

func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) loop() {
	defer m.wg.Done()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		m.schedule()
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		case <-tick.C:
		}
	}
}

// schedule starts as many pending jobs as the limits allow, in FIFO order,
// skipping jobs whose host is at its limit.
func (m *Manager) schedule() {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keep []string
	for _, id := range m.pending {
		if len(m.active) >= m.o.Concurrency {
			keep = append(keep, id)
			continue
		}
		j, err := m.o.Store.GetJob(m.ctx, id)
		if err != nil || j.Status != core.StatusQueued {
			continue // deleted or changed state; drop from pending
		}
		if m.perHost[j.Host] >= m.o.PerHost {
			keep = append(keep, id)
			continue
		}
		ctx, cancel := context.WithCancelCause(m.ctx)
		r := &run{id: id, host: j.Host, cancel: cancel}
		m.active[id] = r
		m.perHost[j.Host]++
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.execute(ctx, r, j)
		}()
	}
	m.pending = keep
}

// SetLimits changes the concurrency limits while the queue runs. Raising one
// starts waiting jobs at once; lowering one never stops a running job, it
// only holds new ones back until the running count is under the limit.
// Values below 1 keep the current limit.
func (m *Manager) SetLimits(total, perHost int) {
	m.mu.Lock()
	if total > 0 {
		m.o.Concurrency = total
	}
	if perHost > 0 {
		m.o.PerHost = perHost
	}
	m.mu.Unlock()
	m.kick()
}

// Limits returns the live concurrency limits.
func (m *Manager) Limits() (total, perHost int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.o.Concurrency, m.o.PerHost
}

func (m *Manager) release(r *run) {
	m.mu.Lock()
	delete(m.active, r.id)
	if m.perHost[r.host]--; m.perHost[r.host] <= 0 {
		delete(m.perHost, r.host)
	}
	delete(m.progress, r.id)
	m.mu.Unlock()
	m.kick()
}

/* ------------------------------------------------------------------ */
/* execution                                                           */
/* ------------------------------------------------------------------ */

func (m *Manager) execute(ctx context.Context, r *run, j *core.Job) {
	defer m.release(r)
	now := time.Now().UTC()
	if j.StartedAt == nil {
		j.StartedAt = &now
	}
	j.EndedAt = nil
	j.Error = ""

	var lastErr error
	for attempt := 1; attempt <= m.o.MaxAttempts; attempt++ {
		if attempt > 1 {
			wait := m.o.Backoff[min(attempt-2, len(m.o.Backoff)-1)]
			m.logf(j.ID, "info", "retrying in %s", wait.Round(time.Second))
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			lastErr = context.Cause(ctx)
			break
		}
		res, err := m.attempt(ctx, r, j)
		if err == nil {
			end := time.Now().UTC()
			j.EndedAt = &end
			j.Error = ""
			j.DestPath = res.RelPath
			j.Size = res.Size
			j.Status = core.StatusDone
			if res.Skipped {
				j.Status = core.StatusSkipped
			}
			j.Progress = core.Progress{Stage: "done", Percent: 100, BytesDone: res.Size, BytesTotal: res.Size}
			m.save(j)
			if res.Skipped {
				m.logf(j.ID, "info", "skipped: %s is already in the library (overwrite policy skip)", res.RelPath)
			} else {
				m.logf(j.ID, "info", "finished: %s (%s)", res.RelPath, humanBytes(res.Size))
			}
			return
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		m.logf(j.ID, "error", "attempt %d failed: %v", attempt, err)
		if m.o.IsPermanent(err) {
			break
		}
	}

	end := time.Now().UTC()
	j.EndedAt = &end
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errDeleted):
		return
	case errors.Is(cause, errCanceledByUser):
		j.Status, j.Error = core.StatusCanceled, ""
	case m.ctx.Err() != nil:
		// Shutting down: leave the row as-is; Start re-queues it.
		return
	default:
		j.Status = core.StatusFailed
		if lastErr != nil {
			j.Error = lastErr.Error()
		}
	}
	j.Progress.SpeedBps, j.Progress.ETASeconds = 0, 0
	m.save(j)
}

// attempt runs one resolve+download, re-resolving once when the media URL
// looks expired.
func (m *Manager) attempt(ctx context.Context, r *run, j *core.Job) (DownloadResult, error) {
	j.Attempts++
	a := core.Attempt{JobID: j.ID, N: j.Attempts, StartedAt: time.Now().UTC()}
	finish := func(err error) {
		end := time.Now().UTC()
		a.EndedAt = &end
		if err != nil {
			a.Error = err.Error()
		}
		if perr := m.o.Store.PutAttempt(context.WithoutCancel(ctx), a); perr != nil {
			m.o.Logf("attempt %s/%d: %v", j.ID, a.N, perr)
		}
	}
	_ = m.o.Store.PutAttempt(ctx, a)

	pageURL, err := url.Parse(j.Request.PageURL)
	if err != nil {
		finish(err)
		return DownloadResult{}, err
	}
	route, err := m.o.Router(pageURL, j.Request.Title, j.Request.Vars)
	if err != nil {
		err = fmt.Errorf("router: %w", err)
		finish(err)
		return DownloadResult{}, err
	}
	j.Rule = route.Rule
	quality := m.o.Quality
	if route.Quality != nil {
		quality = mergeQuality(quality, *route.Quality)
	}
	quality = mergeQuality(quality, j.Request.Quality)
	overwrite := j.Request.OverwritePolicy()
	if j.Request.Overwrite == "" && route.Overwrite != "" {
		overwrite = route.Overwrite
	}
	skipAds := m.o.SkipAds
	if j.Request.SkipAds != nil {
		skipAds = *j.Request.SkipAds
	}

	// The proxy pool, when the route asks for it. The session lives for this
	// attempt only and is closed whatever happens (defer), so a cancel or a
	// delete releases its leases too.
	mode := route.Pool
	if mode == PoolOff {
		mode = ""
	}
	if mode == PoolSpread && m.hostIPBound(j.Host) {
		m.logf(j.ID, "info", "proxy pool: %s links were IP-bound recently; using single instead of spread", j.Host)
		mode = PoolSingle
	}
	var sess PoolSession
	scrub := func(s string) string {
		if sess != nil {
			return sess.Scrub(s)
		}
		return s
	}
	logf := func(level, msg string) { m.logf(j.ID, level, "%s", scrub(msg)) }
	var outcome error
	defer func() {
		if sess != nil {
			sess.Close(outcome)
		}
	}()
	fail := func(err error) (DownloadResult, error) {
		if sess != nil {
			err = &scrubbed{err: err, msg: sess.Scrub(err.Error())}
		}
		outcome = err
		finish(err)
		return DownloadResult{}, err
	}

	direct := route.Direct
	if direct == "" {
		direct = DirectNever
	}
	reresolved, fellBack, wentDirect := false, false, false
	// goDirect leaves the pool for the job's own route (single mode with a
	// failed proxy): a direct session keeps the recorded parts resumable.
	goDirect := func(why error) {
		m.logf(j.ID, "warn", "proxy pool (single): the proxy failed (%s) and direct is %s: resolving the page again directly and resuming", scrub(why.Error()), direct)
		sess.Close(why)
		sess, mode, wentDirect = nil, PoolDirect, true
		if s, err := m.o.Pool(ctx, j.ID, j.Host, PoolDirect, direct, logf); err == nil {
			sess = s
		} else {
			mode = "" // still direct, only without resuming recorded parts
		}
	}
	for {
		if mode != "" && sess == nil {
			if m.o.Pool == nil {
				m.logf(j.ID, "info", "proxy pool: this server runs without one (HYDRA_POOL=off); rule %s asks for %s, going direct", route.Rule, mode)
				mode = ""
			} else {
				s, err := m.o.Pool(ctx, j.ID, j.Host, mode, direct, logf)
				switch {
				case errors.Is(err, ErrPoolOff):
					m.logf(j.ID, "info", "proxy pool: %s; rule %s asks for %s, going direct", err.Error(), route.Rule, mode)
					mode = ""
				case err != nil:
					return fail(fmt.Errorf("proxy pool: %w", err))
				default:
					sess = s
				}
			}
		}
		proxy := route.Proxy
		if sess != nil && sess.Proxy() != "" {
			proxy = sess.Proxy()
		}

		m.setStatus(j, core.StatusResolving, "resolving")
		m.logf(j.ID, "info", "resolving %s (rule %s)", j.Request.PageURL, route.Rule)
		res, err := m.o.Resolve(ctx, j.Request, proxy, quality, logf)
		if err != nil && ctx.Err() == nil && mode == PoolSingle && direct != DirectNever && !wentDirect && m.o.IsProxyFailure(err) {
			goDirect(err)
			continue
		}
		if err != nil {
			if res != nil {
				// Keep what was considered so the job page can show why
				// nothing was picked.
				j.Resolved = res
				if j.Title == "" {
					j.Title = res.Title
				}
			}
			return fail(fmt.Errorf("extract: %w", err))
		}
		j.Resolved = res
		a.Resolver, a.MediaURL = res.Resolver, res.URL
		if j.Title == "" && res.Title != "" {
			j.Title = res.Title
		}
		m.logf(j.ID, "info", "picked %s %s via %s%s", res.Kind, redactURL(res.URL), res.Resolver, dims(res))

		rel, err := route.Render(renderVars(j, res))
		if err != nil {
			return fail(fmt.Errorf("router: %w", err))
		}
		j.DestPath = rel
		m.setStatus(j, core.StatusDownloading, "downloading")

		dl := m.o.Download(j.ID, DownloadInput{
			Resolved: res, RelPath: rel, Overwrite: overwrite, Proxy: proxy,
			Quality: quality, SkipAds: skipAds, PoolMode: mode, Pool: sess,
		}, &sink{m: m, job: j, scrub: scrub})
		if src, ok := dl.(interface{ Pieces() PieceMaps }); ok {
			m.keepPieces(j.ID, src.Pieces())
		}
		r.mu.Lock()
		r.dl = dl
		if r.paused {
			dl.Pause()
		}
		r.mu.Unlock()
		out, err := dl.Run(ctx)
		r.mu.Lock()
		r.dl = nil
		r.mu.Unlock()
		if err == nil {
			finish(nil)
			return out, nil
		}
		if ctx.Err() == nil && mode == PoolSpread && !fellBack && m.o.IsIPBound(err) {
			// The signed link only works from the address that fetched the
			// page, so pieces from other proxies are refused. Resolve and
			// download again through one proxy.
			m.logf(j.ID, "warn", "proxy pool: the media link is IP-bound (%s); falling back to single: resolving and downloading through one pool proxy", scrub(err.Error()))
			m.markIPBound(j.Host)
			sess.Close(err)
			sess, mode, fellBack = nil, PoolSingle, true
			continue
		}
		if ctx.Err() == nil && mode == PoolSingle && direct != DirectNever && !wentDirect && m.o.IsProxyFailure(err) {
			goDirect(err)
			continue
		}
		if !reresolved && ctx.Err() == nil && m.o.IsExpired(err) {
			m.logf(j.ID, "warn", "media URL rejected (%s); resolving again from the page", scrub(err.Error()))
			reresolved = true
			continue
		}
		return fail(err)
	}
}

// scrubbed is an error whose message had proxy credentials removed; it still
// unwraps to the original for errors.Is.
type scrubbed struct {
	err error
	msg string
}

func (e *scrubbed) Error() string { return e.msg }
func (e *scrubbed) Unwrap() error { return e.err }

func (m *Manager) hostIPBound(host string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	at, ok := m.ipBound[host]
	if ok && time.Since(at) > ipBoundMemory {
		delete(m.ipBound, host)
		return false
	}
	return ok
}

func (m *Manager) markIPBound(host string) {
	m.mu.Lock()
	m.ipBound[host] = time.Now()
	m.mu.Unlock()
}

// renderVars are the post-extraction facts the router's templates can use.
func renderVars(j *core.Job, res *core.Resolved) map[string]string {
	v := map[string]string{
		"ext":  strings.TrimPrefix(res.Ext, "."),
		"kind": res.Kind,
		"job":  j.ID,
	}
	if v["ext"] == "" {
		v["ext"] = "mp4"
	}
	if res.Width > 0 {
		v["width"] = strconv.Itoa(res.Width)
	}
	if res.Height > 0 {
		v["height"] = strconv.Itoa(res.Height)
	}
	if res.Duration > 0 {
		v["duration"] = strconv.Itoa(int(res.Duration + 0.5))
	}
	if j.Request.Title == "" && res.Title != "" {
		v["title"] = res.Title
	}
	if j.Request.Dest != "" {
		v["dest"] = j.Request.Dest
	}
	if j.Request.Filename != "" {
		v["filename"] = j.Request.Filename
	}
	return v
}

func mergeQuality(base, over core.Quality) core.Quality {
	if over.MaxHeight > 0 {
		base.MaxHeight = over.MaxHeight
	}
	if over.HighFPS {
		base.HighFPS = true
	}
	return base
}

func (m *Manager) setStatus(j *core.Job, st core.Status, stage string) {
	j.Status = st
	j.Progress.Stage = stage
	m.mu.Lock()
	if r := m.active[j.ID]; r != nil {
		r.mu.Lock()
		if r.paused && st == core.StatusDownloading {
			j.Status = core.StatusPaused
		}
		r.mu.Unlock()
	}
	m.mu.Unlock()
	m.save(j)
}

// save persists a job and announces it.
func (m *Manager) save(j *core.Job) {
	j.UpdatedAt = time.Now().UTC()
	if err := m.o.Store.PutJob(context.WithoutCancel(m.ctx), j); err != nil {
		m.o.Logf("save job %s: %v", j.ID, err)
	}
	cp := *j
	m.bus.publish(core.Event{Type: "job", JobID: j.ID, Job: &cp})
}

func (m *Manager) logf(id, level, format string, args ...any) {
	m.logs.add(core.LogLine{JobID: id, At: time.Now().UTC(), Level: level, Msg: fmt.Sprintf(format, args...)})
}

// sink adapts a download's progress and logs to the manager.
type sink struct {
	m     *Manager
	job   *core.Job
	scrub func(string) string // removes pool proxy credentials
}

// Progress is called from the download's own goroutine: it only touches
// manager state under the lock, never the job struct the worker owns. The
// muxing stage is surfaced by overlay rather than persisted.
func (s *sink) Progress(p core.Progress) {
	s.m.mu.Lock()
	s.m.progress[s.job.ID] = p
	s.m.mu.Unlock()
	s.m.bus.publish(core.Event{Type: "progress", JobID: s.job.ID, Progress: &p})
}

// Pieces forwards a piece-map delta (media.PieceSink). Carriers are proxy
// host:port only, never credentials.
func (s *sink) Pieces(d *core.PieceDelta) {
	s.m.bus.publish(core.Event{Type: "pieces", JobID: s.job.ID, Pieces: d})
}

func (s *sink) Log(level, msg string) {
	if s.scrub != nil {
		msg = s.scrub(msg)
	}
	s.m.logf(s.job.ID, level, "%s", msg)
}

/* ------------------------------------------------------------------ */
/* web.Jobs                                                            */
/* ------------------------------------------------------------------ */

var (
	_ web.Jobs      = (*Manager)(nil)
	_ web.JobPieces = (*Manager)(nil) // the job page's Pieces panel
)

// Submit validates and enqueues a request.
func (m *Manager) Submit(ctx context.Context, req core.Request) (*core.Job, error) {
	req.PageURL = strings.TrimSpace(req.PageURL)
	u, err := url.Parse(req.PageURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: pageUrl must be an absolute http(s) URL", core.ErrInvalid)
	}
	if len(req.Media) > 20 {
		req.Media = req.Media[:20]
	}
	for _, h := range req.Media {
		hu, err := url.Parse(h.URL)
		if err != nil || (hu.Scheme != "http" && hu.Scheme != "https") {
			return nil, fmt.Errorf("%w: media url %q", core.ErrInvalid, h.URL)
		}
	}
	if len(req.Title) > 500 {
		req.Title = req.Title[:500]
	}
	now := time.Now().UTC()
	j := &core.Job{
		ID: newID(), Request: req, Status: core.StatusQueued,
		Host: strings.ToLower(u.Hostname()), Title: strings.TrimSpace(req.Title),
		CreatedAt: now, UpdatedAt: now,
	}
	// Preview the destination now so the client can show it; the real path
	// is rendered again once the media is known.
	if route, err := m.o.Router(u, req.Title, req.Vars); err == nil {
		j.Rule = route.Rule
		preview := renderVars(j, &core.Resolved{Ext: guessExt(req)})
		if rel, err := route.Render(preview); err == nil {
			j.DestPath = rel
		}
	} else {
		return nil, fmt.Errorf("%w: %v", core.ErrInvalid, err)
	}
	if err := m.o.Store.PutJob(ctx, j); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.pending = append(m.pending, j.ID)
	m.mu.Unlock()
	cp := *j
	m.bus.publish(core.Event{Type: "job", JobID: j.ID, Job: &cp})
	m.logf(j.ID, "info", "queued %s", req.PageURL)
	m.kick()
	return j, nil
}

func guessExt(req core.Request) string {
	for _, h := range req.Media {
		if u, err := url.Parse(h.URL); err == nil {
			switch e := strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), ".")); e {
			case "webm", "mkv", "mov", "m4a":
				return e
			}
		}
	}
	return "mp4"
}

// List returns jobs with live progress overlaid.
func (m *Manager) List(ctx context.Context, f web.JobFilter) ([]core.Job, int, error) {
	jobs, total, err := m.o.Store.ListJobs(ctx, store.Filter(f))
	if err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	for i := range jobs {
		m.overlay(&jobs[i])
	}
	m.mu.Unlock()
	return jobs, total, nil
}

// Get returns one job with live progress.
func (m *Manager) Get(ctx context.Context, id string) (*core.Job, error) {
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.overlay(j)
	m.mu.Unlock()
	return j, nil
}

// overlay applies live progress to a stored job. Caller holds m.mu.
func (m *Manager) overlay(j *core.Job) {
	p, ok := m.progress[j.ID]
	if !ok {
		return
	}
	j.Progress = p
	if p.Stage == "muxing" && j.Status == core.StatusDownloading {
		j.Status = core.StatusMuxing
	}
}

// Attempts lists a job's attempts.
func (m *Manager) Attempts(ctx context.Context, id string) ([]core.Attempt, error) {
	return m.o.Store.Attempts(ctx, id)
}

// Logs returns a job's recent log lines.
func (m *Manager) Logs(ctx context.Context, id string, limit int) ([]core.LogLine, error) {
	m.logs.flush()
	return m.o.Store.Logs(ctx, id, limit)
}

// Retry re-queues a finished, failed or canceled job.
func (m *Manager) Retry(ctx context.Context, id string) error {
	m.mu.Lock()
	_, running := m.active[id]
	m.mu.Unlock()
	if running {
		return fmt.Errorf("%w: job is running", core.ErrInvalid)
	}
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if !j.Status.Terminal() && j.Status != core.StatusPaused {
		return fmt.Errorf("%w: job is %s", core.ErrInvalid, j.Status)
	}
	j.Status, j.Error, j.EndedAt = core.StatusQueued, "", nil
	j.Progress = core.Progress{}
	m.save(j)
	m.mu.Lock()
	m.pending = append(m.pending, id)
	m.mu.Unlock()
	m.logf(id, "info", "re-queued")
	m.kick()
	return nil
}

// Pause holds a running download (keeping its worker and partial data) or
// takes a queued job out of the schedule.
func (m *Manager) Pause(ctx context.Context, id string) error {
	m.mu.Lock()
	r := m.active[id]
	m.mu.Unlock()
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if r != nil {
		r.mu.Lock()
		r.paused = true
		if r.dl != nil {
			r.dl.Pause()
		}
		r.mu.Unlock()
		if j.Status == core.StatusDownloading {
			j.Status = core.StatusPaused
			j.Progress.Stage = "held"
			m.save(j)
		}
		return nil
	}
	if j.Status != core.StatusQueued {
		return fmt.Errorf("%w: job is %s", core.ErrInvalid, j.Status)
	}
	j.Status = core.StatusPaused
	j.Progress.Stage = "paused"
	m.save(j)
	return nil
}

// Resume undoes Pause.
func (m *Manager) Resume(ctx context.Context, id string) error {
	m.mu.Lock()
	r := m.active[id]
	m.mu.Unlock()
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if r != nil {
		r.mu.Lock()
		r.paused = false
		if r.dl != nil {
			r.dl.Resume()
		}
		r.mu.Unlock()
		if j.Status == core.StatusPaused {
			j.Status = core.StatusDownloading
			j.Progress.Stage = "downloading"
			m.save(j)
		}
		return nil
	}
	if j.Status != core.StatusPaused {
		return fmt.Errorf("%w: job is %s", core.ErrInvalid, j.Status)
	}
	j.Status = core.StatusQueued
	j.Progress = core.Progress{}
	m.save(j)
	m.mu.Lock()
	m.pending = append(m.pending, id)
	m.mu.Unlock()
	m.kick()
	return nil
}

// Cancel stops a running or queued job.
func (m *Manager) Cancel(ctx context.Context, id string) error {
	m.mu.Lock()
	r := m.active[id]
	m.mu.Unlock()
	if r != nil {
		r.cancel(errCanceledByUser)
		return nil
	}
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if m.o.DiscardWork != nil && j.Status != core.StatusDone && j.Status != core.StatusSkipped {
		m.o.DiscardWork(j) // a canceled job will not resume
	}
	if j.Status.Terminal() {
		return nil
	}
	now := time.Now().UTC()
	j.Status, j.EndedAt = core.StatusCanceled, &now
	m.save(j)
	return nil
}

// SetHidden hides or shows a job in the default listing.
func (m *Manager) SetHidden(ctx context.Context, id string, hidden bool) error {
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	j.Hidden = hidden
	m.save(j)
	return nil
}

// Delete removes a job, cancelling it first; removeFile deletes the output.
func (m *Manager) Delete(ctx context.Context, id string, removeFile bool) error {
	j, err := m.o.Store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	r := m.active[id]
	m.mu.Unlock()
	if r != nil {
		r.cancel(errDeleted)
	} else if m.o.DiscardWork != nil {
		m.o.DiscardWork(j)
	}
	if removeFile && j.DestPath != "" && (j.Status == core.StatusDone || j.Status == core.StatusSkipped) && m.o.RemoveFile != nil {
		if err := m.o.RemoveFile(j.DestPath); err != nil && !errors.Is(err, core.ErrNotFound) {
			return fmt.Errorf("remove file: %w", err)
		}
	}
	m.logs.drop(id)
	m.dropPieces(id)
	if err := m.o.Store.DeleteJob(ctx, id); err != nil {
		return err
	}
	m.bus.publish(core.Event{Type: "removed", JobID: id})
	return nil
}

// keepPieces records a job's current piece map, dropping the oldest
// finished job's beyond keptPieceMaps.
func (m *Manager) keepPieces(id string, src PieceMaps) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.pieceMaps[id]; !ok {
		m.pieceOrder = append(m.pieceOrder, id)
	}
	m.pieceMaps[id] = src
	for len(m.pieceOrder) > keptPieceMaps {
		old := m.pieceOrder[0]
		if _, running := m.active[old]; running {
			break
		}
		m.pieceOrder = m.pieceOrder[1:]
		delete(m.pieceMaps, old)
	}
}

func (m *Manager) dropPieces(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pieceMaps, id)
	for i, x := range m.pieceOrder {
		if x == id {
			m.pieceOrder = append(m.pieceOrder[:i], m.pieceOrder[i+1:]...)
			break
		}
	}
}

// Pieces returns a job's piece map: its running download's, or the last
// one's (in memory only; a restart forgets them). ErrNotFound when there is
// none.
func (m *Manager) Pieces(_ context.Context, id string) (*core.PieceMap, error) {
	m.mu.Lock()
	src := m.pieceMaps[id]
	m.mu.Unlock()
	if src == nil {
		return nil, fmt.Errorf("%w: no piece map for job %s", core.ErrNotFound, id)
	}
	return src.Snapshot(), nil
}

// Piece returns one piece of a job's map in detail.
func (m *Manager) Piece(_ context.Context, id string, track, i int) (*core.PieceInfo, error) {
	m.mu.Lock()
	src := m.pieceMaps[id]
	m.mu.Unlock()
	if src == nil {
		return nil, fmt.Errorf("%w: no piece map for job %s", core.ErrNotFound, id)
	}
	p, ok := src.Piece(track, i)
	if !ok {
		return nil, fmt.Errorf("%w: no piece %d in track %d", core.ErrNotFound, i, track)
	}
	return &p, nil
}

// Subscribe streams events.
func (m *Manager) Subscribe() (<-chan core.Event, func()) { return m.bus.subscribe() }

// Stats summarises the queue.
func (m *Manager) Stats(ctx context.Context) (web.Stats, error) {
	counts, err := m.o.Store.Counts(ctx)
	if err != nil {
		return web.Stats{}, err
	}
	y, mo, d := time.Now().Date()
	bytes, err := m.o.Store.BytesSince(ctx, time.Date(y, mo, d, 0, 0, 0, 0, time.Local))
	if err != nil {
		return web.Stats{}, err
	}
	s := web.Stats{
		Queued:     counts[core.StatusQueued] + counts[core.StatusPaused],
		Active:     counts[core.StatusResolving] + counts[core.StatusDownloading] + counts[core.StatusMuxing],
		Done:       counts[core.StatusDone] + counts[core.StatusSkipped],
		Failed:     counts[core.StatusFailed],
		BytesToday: bytes,
	}
	m.mu.Lock()
	for _, p := range m.progress {
		s.SpeedBps += p.SpeedBps
	}
	s.Running, s.Slots, s.PerHost = len(m.active), m.o.Concurrency, m.o.PerHost
	m.mu.Unlock()
	return s, nil
}

/* ------------------------------------------------------------------ */
/* helpers                                                             */
/* ------------------------------------------------------------------ */

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return strconv.FormatInt(time.Now().UnixMilli(), 36) + hex.EncodeToString(b)
}

// redactURL keeps scheme, host and path; signed query strings are secrets.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "?"
	}
	if u.RawQuery != "" {
		u.RawQuery = "…"
	}
	u.User = nil
	return u.String()
}

func dims(r *core.Resolved) string {
	if r.Height > 0 {
		return fmt.Sprintf(" (%dx%d)", r.Width, r.Height)
	}
	return ""
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
