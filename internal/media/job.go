package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// progressInterval is how often a running job reports progress.
const progressInterval = 500 * time.Millisecond

// errSkipExisting reports that the destination exists and the policy is skip.
var errSkipExisting = errors.New("file already exists and the overwrite policy is \"skip\"")

// Job downloads one Spec. Create it with NewJob and drive it with Run.
type Job struct {
	id   string
	spec Spec
	sink Sink

	ctx context.Context // set by Run

	pmu       sync.Mutex
	paused    bool
	resumeCh  chan struct{}
	prevStage string // stage to restore on Resume

	bytesDone  atomic.Int64
	bytesTotal atomic.Int64
	segsDone   atomic.Int64
	segsTotal  atomic.Int64
	stageVal   atomic.Value // string

	// pctOverride carries a percentage (×100) that byte counters cannot
	// express: the muxing pass, where progress comes from ffmpeg. -1 means
	// "not overridden".
	pctOverride atomic.Int64
	// muxDuration is the length the mux percentage is measured against, in
	// milliseconds: Spec.Duration, or the manifest's when that is unset.
	muxDuration atomic.Int64

	// maxPending records the most segments ever buffered by the ordered
	// writer, so tests can prove the window bound holds.
	maxPending atomic.Int64

	tmpDir string

	// pieces is the spread-mode state when Spec.Pieces is set (see pieces.go).
	pieces *pieceSet
	// pm is the piece map every download path fills in (piecemap.go).
	pm *pieceMap

	// claimed is the output placeholder this job created to reserve its name.
	// If the job does not complete it is removed: the claim guarantees the path
	// did not exist before, so anything there was written by this job.
	claimed string

	// Marked ad breaks left out of the output.
	adBreaks  int
	adSeconds float64

	ranOnce atomic.Bool
}

// NewJob prepares a job; nothing happens until Run.
func NewJob(id string, spec Spec, sink Sink) *Job {
	if sink == nil {
		sink = nopSink{}
	}
	j := &Job{id: id, spec: spec, sink: sink, resumeCh: make(chan struct{}), ctx: context.Background(), pm: newPieceMap()}
	j.stageVal.Store(StageStarting)
	j.pctOverride.Store(-1)
	if spec.Duration > 0 {
		j.muxDuration.Store(int64(spec.Duration * 1000))
	}
	return j
}

type nopSink struct{}

func (nopSink) Progress(core.Progress) {}
func (nopSink) Log(string, string)     {}

func (j *Job) logf(level, format string, args ...any) {
	j.sink.Log(level, fmt.Sprintf(format, args...))
}

func (j *Job) stage() string {
	s, _ := j.stageVal.Load().(string)
	return s
}

func (j *Job) setStage(s string) {
	j.pmu.Lock()
	defer j.pmu.Unlock()
	if j.paused {
		j.prevStage = s // shown again on Resume
		return
	}
	j.stageVal.Store(s)
}

// setDurationHint records the manifest's length for the mux percentage, unless
// the caller already supplied one.
func (j *Job) setDurationHint(secs float64) {
	if secs > 0 && j.spec.Duration <= 0 {
		j.muxDuration.Store(int64(secs * 1000))
	}
}

/* --- pause gate ---------------------------------------------------- */

// gate blocks while the job is paused.
func (j *Job) gate(ctx context.Context) error {
	for {
		j.pmu.Lock()
		if !j.paused {
			j.pmu.Unlock()
			return nil
		}
		ch := j.resumeCh
		j.pmu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// Pause holds every new read and request until Resume. A running ffmpeg mux
// is not paused.
func (j *Job) Pause() {
	j.pmu.Lock()
	defer j.pmu.Unlock()
	if j.paused {
		return
	}
	j.paused = true
	j.resumeCh = make(chan struct{})
	j.prevStage = j.stage()
	j.stageVal.Store(StagePaused)
}

// Resume releases a paused job and restores the stage it was in.
func (j *Job) Resume() {
	j.pmu.Lock()
	defer j.pmu.Unlock()
	if !j.paused {
		return
	}
	j.paused = false
	close(j.resumeCh)
	if j.prevStage != "" {
		j.stageVal.Store(j.prevStage)
	}
}

// Paused reports whether the job is paused.
func (j *Job) Paused() bool {
	j.pmu.Lock()
	defer j.pmu.Unlock()
	return j.paused
}

/* --- progress ------------------------------------------------------ */

func (j *Job) addBytes(n int) { j.bytesDone.Add(int64(n)) }

func (j *Job) reportLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()

	lastBytes := int64(0)
	lastTime := time.Now()
	speed := 0.0

	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			cur := j.bytesDone.Load()
			elapsed := now.Sub(lastTime).Seconds()
			switch {
			case j.Paused():
				speed = 0
			case elapsed > 0:
				inst := float64(cur-lastBytes) / elapsed
				if inst < 0 {
					inst = 0 // a retried body was un-counted
				}
				if speed == 0 {
					speed = inst
				} else {
					speed = speed*0.7 + inst*0.3 // smooth out per-segment bursts
				}
			}
			lastBytes, lastTime = cur, now
			j.emitProgress(speed)
			j.emitPieces(false)
		}
	}
}

func (j *Job) snapshot(speed float64) core.Progress {
	total := j.bytesTotal.Load()
	segs := j.segsTotal.Load()
	segsDone := j.segsDone.Load()
	done := j.bytesDone.Load()

	percent := 0.0
	switch {
	case j.pctOverride.Load() >= 0:
		percent = float64(j.pctOverride.Load()) / 100
	case total > 0:
		percent = float64(done) / float64(total) * 100
	case segs > 0:
		percent = float64(segsDone) / float64(segs) * 100
	}
	if percent > 100 {
		percent = 100
	}

	eta := 0.0
	if speed > 1 && j.pctOverride.Load() < 0 {
		switch {
		case total > done:
			eta = float64(total-done) / speed
		case segs > segsDone && segsDone > 0:
			avg := float64(done) / float64(segsDone)
			eta = avg * float64(segs-segsDone) / speed
		}
	}
	return core.Progress{
		Stage:      j.stage(),
		BytesDone:  done,
		BytesTotal: total,
		SegsDone:   segsDone,
		SegsTotal:  segs,
		Percent:    percent,
		SpeedBps:   speed,
		ETASeconds: eta,
	}
}

func (j *Job) emitProgress(speed float64) { j.sink.Progress(j.snapshot(speed)) }

/* --- run ----------------------------------------------------------- */

// Run downloads the spec and blocks until the file is in place, the job
// fails, or ctx is canceled (ErrCanceled). Progress is reported about every
// 500ms; no Sink call happens after Run returns. On failure the reserved
// output name is freed before Run returns; the work folder is removed too,
// unless the failure is retryable: then it stays for the next Run with the
// same job id to resume from (DiscardWorkDir drops it).
func (j *Job) Run(ctx context.Context) (res Result, err error) {
	if !j.ranOnce.CompareAndSwap(false, true) {
		return Result{}, errors.New("job already ran")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	j.ctx = ctx

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); j.reportLoop(stop) }()

	// settle tidies up before Run returns, so a caller that hears about a
	// failure finds no stray work folder and its old name free for a retry.
	settled := false
	settle := func(ok, keepWork bool) {
		if settled {
			return
		}
		settled = true
		if !ok && j.claimed != "" {
			_ = os.Remove(j.claimed)
		}
		if j.pieces != nil {
			if ok {
				j.pieces.directSummary()
			}
			j.pieces.close()
		}
		j.claimed = ""
		if keepWork {
			detachWorkDir(j.tmpDir) // finished parts wait for the next attempt
		} else {
			releaseWorkDir(j.tmpDir)
		}
		j.tmpDir = ""
		close(stop)
		wg.Wait()
		j.emitPieces(true) // the final map, after the report loop's last delta
	}

	defer func() {
		if r := recover(); r != nil {
			settle(false, false)
			res, err = Result{}, fmt.Errorf("internal error: %v", r)
		}
	}()

	outPath, err := j.dispatch()
	if err != nil {
		if errors.Is(err, errSkipExisting) {
			settle(true, false)
			j.logf("info", "%s exists; skipped", outPath)
			return Result{Path: outPath, Skipped: true}, nil
		}
		canceled := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrCanceled)
		// A retryable failure keeps the work folder, so the next Run of this
		// job id resumes (see resume.go). Cancel, delete and DRM do not.
		// Only when there is recorded progress to resume, and not for a mux
		// failure (ffmpeg would fail the same way again).
		keep := !canceled && !errors.Is(err, ErrDRM) && j.stage() != StageMuxing && hasProgress(j.tmpDir)
		settle(false, keep)
		if canceled {
			return Result{}, ErrCanceled
		}
		return Result{}, err
	}
	settle(true, false)

	var size int64
	if st, e := os.Stat(outPath); e == nil {
		size = st.Size()
	}
	j.stageVal.Store(StageDone)
	j.pctOverride.Store(10000)
	j.emitProgress(0)
	return Result{Path: outPath, Size: size, AdBreaks: j.adBreaks, AdSeconds: j.adSeconds}, nil
}

func (j *Job) dispatch() (string, error) {
	switch j.spec.Kind {
	case core.KindHLS:
		return runHLS(j)
	case core.KindDASH:
		return runDASH(j)
	case core.KindDirect:
		return runDirect(j)
	default:
		return "", fmt.Errorf("unsupported download kind %q", j.spec.Kind)
	}
}

// resolveOutput picks and reserves this job's output path, and creates its
// work folder on the same filesystem.
func (j *Job) resolveOutput() (string, error) {
	p, claimed, err := resolveOutputPath(j.spec)
	if err != nil {
		return p, err
	}
	if claimed {
		j.claimed = p
	}
	dir, err := makeWorkDir(p, j.id)
	if err != nil {
		return "", err
	}
	j.tmpDir = dir
	return p, nil
}

// newJobFetcher wires a fetcher to the job's progress counters and pause gate.
func newJobFetcher(j *Job) (*fetcher, error) {
	f, err := newFetcher(j.spec.Headers, retryCount(j.spec.RetryLimit), backoffOf(j.spec.RetryBackoff),
		j.spec.BandwidthLimitKbps, j.spec.Proxy)
	if err != nil {
		return nil, err
	}
	f.onBytes = j.addBytes
	f.gate = j.gate
	if j.spec.Pieces != nil && j.pieces == nil {
		j.pieces = newPieceSet(j, f)
	}
	return f, nil
}

func retryCount(n int) int {
	switch {
	case n < 0:
		return 0
	case n == 0:
		return 3
	}
	return n
}

func backoffOf(d time.Duration) time.Duration {
	if d <= 0 {
		return 500 * time.Millisecond
	}
	return d
}

// canceled maps a context failure to ErrCanceled.
func (j *Job) canceled() bool { return j.ctx.Err() != nil }
