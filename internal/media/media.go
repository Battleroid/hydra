// Package media downloads one resolved stream (HLS, DASH or a progressive
// file) into a single output file. Segments are fetched in Go with retries,
// rate limiting and AES-128 decryption, then ffmpeg (-c copy) assembles the
// tracks. A Job reports progress through a Sink and is driven by a context.
//
// The package also offers inspection helpers (InspectHLS, InspectDASH, Probe,
// Thumbnail) that the extractor uses to rank candidates without downloading.
package media

import (
	"context"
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

	// Pieces, when set, spreads the download's pieces (byte ranges of a
	// direct file, HLS/DASH segments and init segments) over pool proxies:
	// each try of a piece goes through the proxy Pieces picks, and a failed
	// try retries through a different one. Manifests, keys, subtitles and the
	// direct size probe still go through Proxy (or direct). See pieces.go.
	Pieces ProxyChooser
	// PieceSize is the byte-range part size for a spread direct download;
	// 0 picks 4–16 MiB from the file size and Pieces.Width().
	PieceSize int64
	// PieceTimeout ends a piece try that has received nothing for this long;
	// 0 = 30s. It only applies with Pieces.
	PieceTimeout time.Duration
	// DirectFallback lets a piece the pool proxies cannot carry go over the
	// job's own route (Proxy, or direct) instead of failing the download:
	// when Pieces has no proxy left to hand out, or the piece used up its
	// tries through pool proxies. A link refused through two proxies before
	// any got through (ErrIPBound) still fails: the queue retries it in
	// single mode.
	DirectFallback bool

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

// ProxyChooser hands out a proxy for each try of each piece in spread mode.
// The proxy pool implements it over the proxies it leased for the job.
type ProxyChooser interface {
	// Pick returns the proxy URL for one try of one piece; attempt counts
	// from 0 per piece, and a retry should land on a different proxy than the
	// try before it when there is one. Pick may block while every proxy is at
	// its per-proxy limit, and fails when no usable proxy is left. report
	// must be called exactly once, when the try ends: ok with the bytes it
	// carried, or the HTTP status that failed it (0 for a connection or
	// content failure, PieceCanceled when the try was abandoned and says
	// nothing about the proxy). A proxyURL of "" (DirectCarrier) sends the
	// try over the job's own route.
	Pick(ctx context.Context, piece, attempt int) (proxyURL string, report func(ok bool, bytes int64, status int), err error)
	// Width is how many pieces may be in flight at once.
	Width() int
}

// DirectCarrier is the proxy URL a ProxyChooser returns for a try that goes
// over the job's own route rather than a pool proxy (direct mix).
const DirectCarrier = ""

// DirectPieces is a ProxyChooser with no proxies: every piece goes over the
// job's own route, N at a time. A job that left the pool part-way (single
// mode, its proxy died) uses it to resume the parts it already recorded.
type DirectPieces struct{ N int }

// Pick implements ProxyChooser.
func (DirectPieces) Pick(context.Context, int, int) (string, func(bool, int64, int), error) {
	return DirectCarrier, func(bool, int64, int) {}, nil
}

// Width implements ProxyChooser.
func (d DirectPieces) Width() int { return max(d.N, 1) }

func (DirectPieces) directOnly() bool { return true }

// PieceCanceled is the status of a piece try that was abandoned (the job was
// canceled or a sibling failed): no verdict on the proxy.
const PieceCanceled = -1

// PieceTampered is the status of a piece try whose TLS certificate failed to
// verify through the proxy on a host that verified elsewhere: the proxy
// intercepts TLS, and the pool bans it.
const PieceTampered = -2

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
	// ErrIPBound is returned in spread mode when pieces were refused (401 or
	// 403) through two or more pool proxies before any piece got through,
	// while the job's own route had just fetched the manifest or size probe:
	// the signed link is tied to the address that resolved it.
	ErrIPBound = errors.New("the media link looks bound to the address that resolved it")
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
