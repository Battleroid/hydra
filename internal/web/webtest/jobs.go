// Package webtest holds in-memory fakes of the web package's service
// interfaces (Jobs, Rules, Library, Tokens, System), for tests and for the
// webdemo command. They are small and honest rather than clever: enough
// behaviour to exercise the handlers and to make the UI look alive.
package webtest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// Jobs is an in-memory queue. Everything is guarded by one mutex; events are
// pushed to subscribers without blocking (a full subscriber gets "resync").
type Jobs struct {
	mu       sync.Mutex
	jobs     map[string]*core.Job
	order    []string // newest first
	attempts map[string][]core.Attempt
	logs     map[string][]core.LogLine
	subs     map[chan core.Event]struct{}
	seq      int
	now      func() time.Time
	pieces   map[string]PieceSource

	// SubmitErr, when set, is returned by Submit (for error-path tests).
	SubmitErr error
	// Deleted records the ids removed with Delete and whether the file went too.
	Deleted map[string]bool
}

// NewJobs returns an empty queue.
func NewJobs() *Jobs {
	return &Jobs{
		jobs: map[string]*core.Job{}, attempts: map[string][]core.Attempt{}, logs: map[string][]core.LogLine{},
		subs: map[chan core.Event]struct{}{}, now: time.Now, Deleted: map[string]bool{},
	}
}

// SetClock replaces the time source.
func (j *Jobs) SetClock(now func() time.Time) { j.mu.Lock(); j.now = now; j.mu.Unlock() }

func (j *Jobs) emitLocked(ev core.Event) {
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
			select { // full: drop one old event to make room for the resync
			case <-ch:
			default:
			}
			select {
			case ch <- core.Event{Type: "resync"}:
			default:
			}
		}
	}
}

func (j *Jobs) logLocked(id, level, msg string) {
	l := core.LogLine{JobID: id, At: j.now(), Level: level, Msg: msg}
	j.logs[id] = append(j.logs[id], l)
	j.emitLocked(core.Event{Type: "log", JobID: id, Log: &l})
}

func (j *Jobs) changedLocked(job *core.Job) {
	job.UpdatedAt = j.now()
	cp := *job
	j.emitLocked(core.Event{Type: "job", JobID: job.ID, Job: &cp})
}

// Add inserts a prepared job (tests and the demo seed). It is stored as is.
func (j *Jobs) Add(job core.Job) *core.Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job.ID == "" {
		j.seq++
		job.ID = fmt.Sprintf("job%04d", j.seq)
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = j.now()
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = job.CreatedAt
	}
	cp := job
	j.jobs[job.ID] = &cp
	j.order = append([]string{job.ID}, j.order...)
	return &cp
}

// SetAttempts and SetLogs seed a job's history.
func (j *Jobs) SetAttempts(id string, a []core.Attempt) {
	j.mu.Lock()
	j.attempts[id] = a
	j.mu.Unlock()
}
func (j *Jobs) SetLogs(id string, l []core.LogLine) { j.mu.Lock(); j.logs[id] = l; j.mu.Unlock() }

// Emit pushes an event to every subscriber, as the real queue would.
func (j *Jobs) Emit(ev core.Event) { j.mu.Lock(); j.emitLocked(ev); j.mu.Unlock() }

// Subscribers is the number of open subscriptions.
func (j *Jobs) Subscribers() int { j.mu.Lock(); defer j.mu.Unlock(); return len(j.subs) }

// Submit queues a job. The title is the last path segment of the page URL.
func (j *Jobs) Submit(_ context.Context, req core.Request) (*core.Job, error) {
	if j.SubmitErr != nil {
		return nil, j.SubmitErr
	}
	u, err := url.Parse(req.PageURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: bad page url", core.ErrInvalid)
	}
	title := req.Title
	if title == "" {
		title = strings.Trim(u.Path, "/")
		if title == "" {
			title = u.Host
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seq++
	now := j.now()
	job := &core.Job{
		ID: fmt.Sprintf("job%04d", j.seq), Request: req, Status: core.StatusQueued, Host: strings.ToLower(u.Hostname()), Title: title,
		Rule: "default", DestPath: "Inbox/" + strings.ReplaceAll(title, "/", "-") + ".mp4", CreatedAt: now, UpdatedAt: now,
	}
	j.jobs[job.ID] = job
	j.order = append([]string{job.ID}, j.order...)
	j.logLocked(job.ID, "info", "queued "+req.PageURL)
	j.changedLocked(job)
	cp := *job
	return &cp, nil
}

func (j *Jobs) matches(job *core.Job, f web.JobFilter) bool {
	if job.Hidden && !f.ShowHidden {
		return false
	}
	if len(f.Status) > 0 && !slices.Contains(f.Status, job.Status) {
		return false
	}
	if f.Host != "" && job.Host != f.Host {
		return false
	}
	if len(f.Hosts) > 0 && !slices.Contains(f.Hosts, job.Host) || slices.Contains(f.NotHosts, job.Host) {
		return false
	}
	has := func(list []string, v string) bool {
		return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, v) })
	}
	kind := ""
	if job.Resolved != nil {
		kind = job.Resolved.Kind
	}
	if len(f.Rules) > 0 && !has(f.Rules, job.Rule) || has(f.NotRules, job.Rule) {
		return false
	}
	if len(f.Kinds) > 0 && !has(f.Kinds, kind) || has(f.NotKinds, kind) {
		return false
	}
	in := func(w [2]time.Time) bool {
		return (w[0].IsZero() || !job.CreatedAt.Before(w[0])) && (w[1].IsZero() || job.CreatedAt.Before(w[1]))
	}
	span := func(r [2]int64) bool { return job.Size >= r[0] && (r[1] < 0 || job.Size <= r[1]) }
	for _, w := range f.AddedIn {
		if !in(w) {
			return false
		}
	}
	for _, w := range f.AddedNot {
		if in(w) {
			return false
		}
	}
	for _, r := range f.SizeIn {
		if !span(r) {
			return false
		}
	}
	for _, r := range f.SizeNot {
		if span(r) {
			return false
		}
	}
	hay := strings.ToLower(job.Title + " " + job.Request.PageURL + " " + job.DestPath)
	if f.Query != "" {
		for _, w := range strings.Fields(strings.ToLower(f.Query)) {
			if !strings.Contains(hay, w) {
				return false
			}
		}
	}
	for _, t := range f.Terms {
		if !strings.Contains(hay, strings.ToLower(t)) {
			return false
		}
	}
	for _, t := range f.NotTerms {
		if strings.Contains(hay, strings.ToLower(t)) {
			return false
		}
	}
	return true
}

// statusRank mirrors the store's order: running, waiting, stopped, finished.
func statusRank(st core.Status) int {
	switch st {
	case core.StatusDownloading:
		return 0
	case core.StatusMuxing:
		return 1
	case core.StatusResolving:
		return 2
	case core.StatusQueued:
		return 3
	case core.StatusPaused:
		return 4
	case core.StatusFailed:
		return 5
	case core.StatusDone:
		return 6
	}
	return 7
}

// sortJobs orders like store.ListJobs: by the key, then newest first.
func sortJobs(all []core.Job, key string, desc bool) {
	cmp := func(a, b core.Job) int {
		switch key {
		case "title":
			return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		case "host":
			return strings.Compare(a.Host, b.Host)
		case "status":
			return statusRank(a.Status) - statusRank(b.Status)
		case "size":
			return int(a.Size - b.Size)
		case "dest":
			return strings.Compare(strings.ToLower(a.DestPath), strings.ToLower(b.DestPath))
		case "updated":
			return a.UpdatedAt.Compare(b.UpdatedAt)
		case "added":
			if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		}
		return 0
	}
	if !slices.Contains([]string{"title", "host", "status", "size", "dest", "added", "updated"}, key) {
		key, desc = "added", true
	}
	slices.SortStableFunc(all, func(a, b core.Job) int {
		c := cmp(a, b)
		if desc {
			c = -c
		}
		if c != 0 || key == "added" {
			return c
		}
		if c = b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
}

// List filters and sorts; newest first unless the filter says otherwise.
func (j *Jobs) List(_ context.Context, f web.JobFilter) ([]core.Job, int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var all []core.Job
	for _, id := range j.order {
		if job := j.jobs[id]; j.matches(job, f) {
			all = append(all, *job)
		}
	}
	sortJobs(all, f.Sort, f.Desc)
	total := len(all)
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Offset >= len(all) {
		return nil, total, nil
	}
	all = all[f.Offset:]
	if len(all) > f.Limit {
		all = all[:f.Limit]
	}
	return all, total, nil
}

func (j *Jobs) get(id string) (*core.Job, error) {
	job, ok := j.jobs[id]
	if !ok {
		return nil, fmt.Errorf("job %q: %w", id, core.ErrNotFound)
	}
	return job, nil
}

// Get returns a copy of one job.
func (j *Jobs) Get(_ context.Context, id string) (*core.Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, err := j.get(id)
	if err != nil {
		return nil, err
	}
	cp := *job
	return &cp, nil
}

func (j *Jobs) Attempts(_ context.Context, id string) ([]core.Attempt, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.get(id); err != nil {
		return nil, err
	}
	return slices.Clone(j.attempts[id]), nil
}

func (j *Jobs) Logs(_ context.Context, id string, limit int) ([]core.LogLine, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.get(id); err != nil {
		return nil, err
	}
	l := j.logs[id]
	if limit > 0 && len(l) > limit {
		l = l[len(l)-limit:]
	}
	return slices.Clone(l), nil
}

func (j *Jobs) transition(id string, from []core.Status, to core.Status, verb string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, err := j.get(id)
	if err != nil {
		return err
	}
	if len(from) > 0 && !slices.Contains(from, job.Status) {
		return fmt.Errorf("%w: cannot %s a %s download", core.ErrInvalid, verb, job.Status)
	}
	job.Status = to
	if to == core.StatusQueued {
		job.Error = ""
		job.Progress = core.Progress{}
		job.Attempts++
	}
	j.logLocked(id, "info", verb)
	j.changedLocked(job)
	return nil
}

func (j *Jobs) Retry(_ context.Context, id string) error {
	return j.transition(id, []core.Status{core.StatusFailed, core.StatusCanceled, core.StatusSkipped}, core.StatusQueued, "retry")
}

func (j *Jobs) Pause(_ context.Context, id string) error {
	return j.transition(id, []core.Status{core.StatusQueued, core.StatusResolving, core.StatusDownloading}, core.StatusPaused, "pause")
}

func (j *Jobs) Resume(_ context.Context, id string) error {
	return j.transition(id, []core.Status{core.StatusPaused}, core.StatusQueued, "resume")
}

func (j *Jobs) Cancel(_ context.Context, id string) error {
	j.mu.Lock()
	job, err := j.get(id)
	terminal := err == nil && job.Status.Terminal()
	j.mu.Unlock()
	if err != nil {
		return err
	}
	if terminal {
		return fmt.Errorf("%w: the download already ended", core.ErrInvalid)
	}
	return j.transition(id, nil, core.StatusCanceled, "cancel")
}

func (j *Jobs) SetHidden(_ context.Context, id string, hidden bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, err := j.get(id)
	if err != nil {
		return err
	}
	job.Hidden = hidden
	j.changedLocked(job)
	return nil
}

func (j *Jobs) Delete(_ context.Context, id string, removeFile bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.get(id); err != nil {
		return err
	}
	delete(j.jobs, id)
	j.order = slices.DeleteFunc(j.order, func(s string) bool { return s == id })
	j.Deleted[id] = removeFile
	j.emitLocked(core.Event{Type: "removed", JobID: id})
	return nil
}

// Subscribe returns a buffered event channel and its cancel.
func (j *Jobs) Subscribe() (<-chan core.Event, func()) {
	ch := make(chan core.Event, 32)
	j.mu.Lock()
	j.subs[ch] = struct{}{}
	j.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			j.mu.Lock()
			delete(j.subs, ch)
			j.mu.Unlock()
		})
	}
}

// Stats counts jobs by state.
func (j *Jobs) Stats(_ context.Context) (web.Stats, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var s web.Stats
	for _, job := range j.jobs {
		switch {
		case job.Status == core.StatusQueued:
			s.Queued++
		case job.Status.Active():
			s.Active++
			s.SpeedBps += job.Progress.SpeedBps
		case job.Status == core.StatusDone:
			s.Done++
			s.BytesToday += job.Size
		case job.Status == core.StatusFailed:
			s.Failed++
		}
	}
	s.Running, s.Slots, s.PerHost = s.Active, 3, 2
	return s, nil
}

// ---- simulation, for the demo ----

// Step advances every non-terminal, non-paused job by one tick (about what a
// real worker would do in a second), emitting job, progress and log events.
func (j *Jobs) Step(rng *rand.Rand) {
	j.mu.Lock()
	defer j.mu.Unlock()
	ids := slices.Clone(j.order)
	for _, id := range ids {
		job := j.jobs[id]
		switch job.Status {
		case core.StatusQueued:
			if j.activeLocked() >= 3 {
				continue
			}
			job.Status = core.StatusResolving
			job.Attempts = max(job.Attempts, 1)
			j.attempts[id] = append(j.attempts[id], core.Attempt{JobID: id, N: job.Attempts, StartedAt: j.now(), Resolver: "html:video-tag"})
			j.logLocked(id, "info", "resolving "+job.Request.PageURL)
			j.changedLocked(job)
		case core.StatusResolving:
			if rng.IntN(3) != 0 {
				continue
			}
			total := int64(80+rng.IntN(900)) * 1_000_000
			h := []int{480, 720, 1080}[rng.IntN(3)]
			job.Resolved = &core.Resolved{
				Kind: core.KindHLS, URL: "https://cdn." + job.Host + "/hls/" + job.ID + "/master.m3u8", Ext: "mp4", Width: h * 16 / 9, Height: h, FPS: 30,
				Duration: float64(60 + rng.IntN(3000)), Resolver: "html:video-tag", Size: total,
				Candidates: []core.Candidate{
					{URL: "https://cdn." + job.Host + "/hls/" + job.ID + "/master.m3u8", Source: "hint", Kind: core.KindHLS, Accepted: true, Reason: "best variant under the height cap", Height: h, Score: 9.1},
					{URL: "https://cdn." + job.Host + "/ads/preroll.mp4", Source: "browser", Kind: core.KindDirect, Reason: "3 s long: looks like an ad", Height: 360, Score: 1.2},
				},
			}
			job.Status = core.StatusDownloading
			job.Progress = core.Progress{Stage: "downloading", BytesTotal: total, SegsTotal: 200 + int64(rng.IntN(600))}
			j.logLocked(id, "info", fmt.Sprintf("picked %dp HLS, %s", h, "about "+fmt.Sprint(total/1_000_000)+" MB"))
			j.changedLocked(job)
		case core.StatusDownloading:
			p := &job.Progress
			speed := float64(2_000_000 + rng.IntN(9_000_000))
			p.SpeedBps = speed
			p.BytesDone = min(p.BytesDone+int64(speed), p.BytesTotal)
			p.SegsDone = min(p.SegsTotal, int64(float64(p.SegsTotal)*float64(p.BytesDone)/float64(p.BytesTotal)))
			p.Percent = float64(p.BytesDone) / float64(p.BytesTotal) * 100
			p.ETASeconds = float64(p.BytesTotal-p.BytesDone) / speed
			if p.BytesDone >= p.BytesTotal {
				job.Status = core.StatusMuxing
				p.Stage, p.SpeedBps, p.ETASeconds = "muxing", 0, 0
				j.logLocked(id, "info", "all segments downloaded, muxing")
				j.changedLocked(job)
				continue
			}
			if rng.IntN(400) == 0 {
				job.Status = core.StatusFailed
				job.Error = "segment 41 returned 403 three times"
				p.SpeedBps = 0
				j.logLocked(id, "error", job.Error)
				now := j.now()
				if at := j.attempts[id]; len(at) > 0 {
					at[len(at)-1].EndedAt, at[len(at)-1].Error = &now, job.Error
				}
				j.changedLocked(job)
				continue
			}
			if rng.IntN(2) == 0 {
				j.logLocked(id, "debug", fmt.Sprintf("segment %d/%d ok", p.SegsDone, p.SegsTotal))
			}
			cp := *p
			j.emitLocked(core.Event{Type: "progress", JobID: id, Progress: &cp})
		case core.StatusMuxing:
			if rng.IntN(2) != 0 {
				continue
			}
			job.Status = core.StatusDone
			job.Size = job.Progress.BytesTotal
			job.Progress.Percent = 100
			now := j.now()
			job.EndedAt = &now
			if at := j.attempts[id]; len(at) > 0 {
				at[len(at)-1].EndedAt = &now
			}
			j.logLocked(id, "info", "filed as "+job.DestPath)
			j.changedLocked(job)
		}
	}
}

func (j *Jobs) activeLocked() int {
	n := 0
	for _, job := range j.jobs {
		if job.Status.Active() {
			n++
		}
	}
	return n
}
