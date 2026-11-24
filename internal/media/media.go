// Package media downloads one resolved stream (HLS, DASH or a progressive
// file) into a single output file. Segments are fetched in Go with retries,
// rate limiting and AES-128 decryption, then ffmpeg (-c copy) assembles the
// tracks. A Job reports progress through a Sink and is driven by a context.
//
// The package also offers inspection helpers (InspectHLS, InspectDASH, Probe,
// Thumbnail) that the extractor uses to rank candidates without downloading.
package media

import (
	"errors"
	"fmt"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Spec is everything a Job needs to produce one file.
type Spec struct {
	Kind    string // core.KindHLS | core.KindDASH | core.KindDirect
	URL     string // manifest or file URL
	Headers core.Headers

	// HLS: explicit media playlists. Empty means auto-pick from the master
	// (pixels, then bandwidth, then fps, capped by Quality). An AudioURL with
	// no VideoURL is an audio-only download.
	VideoURL, AudioURL string
	// DASH: explicit representation / period IDs. Empty means auto-pick.
	RepID, AudioRep, PeriodID string
	Quality                   core.Quality

	OutputDir string // absolute dir, already routed and sandboxed by the caller
	Filename  string // stem without extension; slashes are not allowed
	Ext       string // output extension without dot ("mp4", "mkv", "webm", "m4a")
	Overwrite string // core.OverwriteRename | OverwriteReplace | OverwriteSkip
	Title     string // optional: written as the container's title tag

	// Proxy applies to Go fetches and to ffmpeg: "" (direct),
	// "http://[user:pass@]host:port", "socks5://[user:pass@]host:port" (local
	// DNS) or "socks5h://..." (DNS resolved by the proxy).
	Proxy string

	SegmentConcurrency int           // parallel segment fetches; 0 = 4, max 32
	RetryLimit         int           // retries per request; 0 = 3, negative = none
	RetryBackoff       time.Duration // first retry delay, doubling; 0 = 500ms
	BandwidthLimitKbps int           // KiB/s across the whole job; 0 = unlimited

	// EmbedSubtitles: HLS takes the chosen variant's non-forced SUBTITLES
	// group, DASH its WebVTT representations, and muxes them in. When false
	// subtitles are only fetched if listed in Subtitles, and are written as
	// sidecar .vtt files.
	EmbedSubtitles bool
	Subtitles      []Subtitle // explicit subtitle playlists / files (optional)
	SkipAds        bool       // drop EXT-X-CUE-OUT … CUE-IN spans (HLS)

	Duration float64 // hint for the mux percentage; 0 = use the manifest's
}

// Subtitle is one explicitly selected subtitle track.
type Subtitle struct {
	URL  string // HLS subtitle playlist or a plain .vtt file
	Lang string
	Name string
}

// Sink receives a running job's progress and log lines. Calls come from the
// job's own goroutines and stop before Run returns.
type Sink interface {
	Progress(core.Progress)
	Log(level, msg string) // level: debug | info | warn | error
}

// Result describes a finished job.
type Result struct {
	Path      string
	Size      int64
	Skipped   bool // the destination existed and the policy was skip
	AdBreaks  int
	AdSeconds float64
}

// Stages reported in core.Progress.Stage.
const (
	StageStarting    = "starting"
	StageReading     = "reading manifest"
	StageConnecting  = "connecting"
	StageDownloading = "downloading"
	StageVideo       = "downloading video"
	StageAudio       = "downloading audio"
	StageSubtitles   = "downloading subtitles"
	StageMuxing      = "muxing"
	StagePaused      = "paused"
	StageDone        = "done"
)

var (
	// ErrCanceled is returned by Run when its context is canceled.
	ErrCanceled = errors.New("canceled")
	// ErrDRM is returned for streams protected by DRM (SAMPLE-AES, DASH
	// ContentProtection). AES-128 is not DRM and is supported.
	ErrDRM = errors.New("stream is DRM protected")
)

// HTTPError is returned (wrapped) when a request fails with a status that
// retrying did not fix. Callers re-resolve on 401/403/404/410.
type HTTPError struct {
	Status int
	URL    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d for %s", e.Status, shortURL(e.URL))
}
