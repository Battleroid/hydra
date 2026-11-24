// Package core holds the types every other package shares: what a client asks
// for (Request), what extraction found (Resolved), and the persisted job model.
// It has no dependencies so that extract, router, queue, store and web can all
// import it without cycles.
package core

import "time"

// Headers are the request headers a download needs to look like the browser
// that saw the page. Empty fields are not sent.
type Headers struct {
	Referer       string `json:"referer,omitempty"`
	Origin        string `json:"origin,omitempty"`
	UserAgent     string `json:"userAgent,omitempty"`
	Cookie        string `json:"cookie,omitempty"`
	Authorization string `json:"authorization,omitempty"`
}

// Merge returns h with every empty field filled from o.
func (h Headers) Merge(o Headers) Headers {
	if h.Referer == "" {
		h.Referer = o.Referer
	}
	if h.Origin == "" {
		h.Origin = o.Origin
	}
	if h.UserAgent == "" {
		h.UserAgent = o.UserAgent
	}
	if h.Cookie == "" {
		h.Cookie = o.Cookie
	}
	if h.Authorization == "" {
		h.Authorization = o.Authorization
	}
	return h
}

// MediaHint is a media URL a client saw on the page (a <video> currentSrc, a
// manifest in the resource timeline). Hints are candidates, never trusted.
type MediaHint struct {
	URL     string   `json:"url"`
	Kind    string   `json:"kind,omitempty"` // hls | dash | direct | "" (unknown)
	Headers *Headers `json:"headers,omitempty"`
}

// Quality bounds variant selection. Zero values mean "best available".
type Quality struct {
	MaxHeight int  `json:"maxHeight,omitempty"`
	HighFPS   bool `json:"highFps,omitempty"` // allow >31 fps variants to win
}

// Overwrite policies for an existing file at the destination.
const (
	OverwriteRename    = "rename"
	OverwriteReplace   = "overwrite"
	OverwriteSkip      = "skip"
	defaultOverwriteOK = OverwriteRename
)

// Request is what a client (userscript, extension, UI, API) submits.
type Request struct {
	PageURL   string            `json:"pageUrl"`
	Title     string            `json:"title,omitempty"`
	Media     []MediaHint       `json:"media,omitempty"`
	Headers   Headers           `json:"headers,omitempty"`
	Vars      map[string]string `json:"vars,omitempty"`
	Dest      string            `json:"dest,omitempty"`     // relative dir override (still sandboxed)
	Filename  string            `json:"filename,omitempty"` // stem override, no extension
	Quality   Quality           `json:"quality,omitempty"`
	Overwrite string            `json:"overwrite,omitempty"`
	SkipAds   *bool             `json:"skipAds,omitempty"`
}

// OverwritePolicy returns the request's overwrite policy or the default.
func (r Request) OverwritePolicy() string {
	switch r.Overwrite {
	case OverwriteRename, OverwriteReplace, OverwriteSkip:
		return r.Overwrite
	}
	return defaultOverwriteOK
}

// Kinds of downloadable media.
const (
	KindHLS    = "hls"
	KindDASH   = "dash"
	KindDirect = "direct"
)

// Candidate is one URL extraction considered, kept for the job detail page so
// a wrong pick can be understood without re-running anything.
type Candidate struct {
	URL      string  `json:"url"`
	FinalURL string  `json:"finalUrl,omitempty"`
	Source   string  `json:"source"` // hint | site:<name> | html:<where> | browser | ytdlp
	Kind     string  `json:"kind,omitempty"`
	Accepted bool    `json:"accepted"`
	Reason   string  `json:"reason,omitempty"` // why rejected, or what made it win
	Score    float64 `json:"score,omitempty"`
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	Size     int64   `json:"size,omitempty"`
}

// Resolved is the result of extraction: one concrete thing to download, with
// the headers that were proven to work for it.
type Resolved struct {
	Kind     string  `json:"kind"`
	URL      string  `json:"url"` // manifest URL (hls/dash) or file URL (direct), after redirects
	Headers  Headers `json:"headers"`
	Title    string  `json:"title,omitempty"`
	Ext      string  `json:"ext"` // output extension without dot (mp4, mkv, webm, m4a...)
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	FPS      float64 `json:"fps,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Size     int64   `json:"size,omitempty"` // direct only, from Content-Range
	Resolver string  `json:"resolver"`       // which stage produced it

	// Track selection inside a manifest. Empty means "let the downloader pick
	// the best" (highest pixels, then bandwidth, capped by Quality).
	VideoURL string `json:"videoUrl,omitempty"` // HLS media playlist
	AudioURL string `json:"audioUrl,omitempty"` // HLS audio rendition playlist
	RepID    string `json:"repId,omitempty"`    // DASH video representation
	AudioRep string `json:"audioRep,omitempty"` // DASH audio representation
	PeriodID string `json:"periodId,omitempty"`

	Candidates []Candidate `json:"candidates,omitempty"`
}

// Status of a job.
type Status string

const (
	StatusQueued      Status = "queued"
	StatusResolving   Status = "resolving"
	StatusDownloading Status = "downloading"
	StatusMuxing      Status = "muxing"
	StatusPaused      Status = "paused"
	StatusDone        Status = "done"
	StatusFailed      Status = "failed"
	StatusCanceled    Status = "canceled"
	StatusSkipped     Status = "skipped" // destination existed and policy was skip
)

// Active reports whether the job holds (or is about to hold) a worker.
func (s Status) Active() bool {
	switch s {
	case StatusResolving, StatusDownloading, StatusMuxing:
		return true
	}
	return false
}

// Terminal reports whether the job will not run again without a retry.
func (s Status) Terminal() bool {
	switch s {
	case StatusDone, StatusFailed, StatusCanceled, StatusSkipped:
		return true
	}
	return false
}

// Job is the persisted job model.
type Job struct {
	ID        string     `json:"id"`
	Request   Request    `json:"request"`
	Status    Status     `json:"status"`
	Host      string     `json:"host"`
	Title     string     `json:"title"`
	Rule      string     `json:"rule,omitempty"`
	DestPath  string     `json:"destPath,omitempty"` // relative to the library root
	Error     string     `json:"error,omitempty"`
	Attempts  int        `json:"attempts"`
	Hidden    bool       `json:"hidden,omitempty"`
	Resolved  *Resolved  `json:"resolved,omitempty"`
	Progress  Progress   `json:"progress"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Size      int64      `json:"size,omitempty"` // final file size
}

// Progress is the live counter set for a running job.
type Progress struct {
	Stage      string  `json:"stage,omitempty"`
	BytesDone  int64   `json:"bytesDone"`
	BytesTotal int64   `json:"bytesTotal"`
	SegsDone   int64   `json:"segsDone"`
	SegsTotal  int64   `json:"segsTotal"`
	Percent    float64 `json:"percent"`
	SpeedBps   float64 `json:"speedBps"`
	ETASeconds float64 `json:"etaSeconds,omitempty"`
}

// Attempt records one run of a job.
type Attempt struct {
	JobID     string     `json:"jobId"`
	N         int        `json:"n"`
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Resolver  string     `json:"resolver,omitempty"`
	MediaURL  string     `json:"mediaUrl,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// LogLine is one job log entry.
type LogLine struct {
	JobID string    `json:"jobId"`
	At    time.Time `json:"at"`
	Level string    `json:"level"` // debug | info | warn | error
	Msg   string    `json:"msg"`
}

// Event is pushed to SSE subscribers. Type is "job" (Job set: state changed),
// "progress" (JobID + Progress), "log" (Log set), "pieces" (JobID + Pieces:
// a piece-map delta) or "removed" (JobID).
type Event struct {
	Type     string      `json:"type"`
	JobID    string      `json:"jobId"`
	Job      *Job        `json:"job,omitempty"`
	Progress *Progress   `json:"progress,omitempty"`
	Log      *LogLine    `json:"log,omitempty"`
	Pieces   *PieceDelta `json:"pieces,omitempty"`
}
