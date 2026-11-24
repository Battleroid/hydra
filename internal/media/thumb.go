package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// ThumbOptions describes an animated preview. Zero values take the defaults.
type ThumbOptions struct {
	URL      string // stream (manifest, file URL or local path)
	Headers  core.Headers
	Proxy    string
	Duration float64 // stream length, to seek past intros; 0 = unknown
	// StartFrac is where to start, as a fraction of Duration (default 0.15).
	StartFrac float64
	Width     int     // default 180
	Seconds   float64 // default 2
	FPS       int     // default 10
	// MaxBytes rejects a preview larger than this; 0 = no limit.
	MaxBytes int
	// Timeout bounds the ffmpeg run when ctx has no deadline (default 45s).
	Timeout time.Duration
}

// Thumbnail renders a short looping animated WebP by seeking a little way in
// and grabbing a couple of seconds of low-res frames. ffmpeg reads HLS/DASH
// manifests and progressive files directly, and for VOD HLS its input seek
// skips straight to the segment it needs, so this fetches roughly one segment.
func Thumbnail(ctx context.Context, o ThumbOptions) ([]byte, error) {
	if strings.TrimSpace(o.URL) == "" {
		return nil, errors.New("no stream URL to preview")
	}
	ff := findFFmpeg()
	if !ff.Found {
		return nil, errors.New("ffmpeg is required for previews but was not found")
	}

	width := o.Width
	if width <= 0 {
		width = 180
	}
	secs := o.Seconds
	if secs <= 0 {
		secs = 2
	}
	fps := o.FPS
	if fps <= 0 {
		fps = 10
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	// Seek a little way in to skip black intros/slates, but stay inside the clip.
	start := 0.0
	if o.Duration > 0 {
		frac := o.StartFrac
		if frac <= 0 {
			frac = 0.15
		}
		start = o.Duration * frac
		if latest := o.Duration - secs - 0.5; start > latest {
			start = math.Max(0, latest)
		}
	} else {
		start = 1.0 // unknown length (progressive): nudge past the first frame
	}

	dir, err := os.MkdirTemp("", "hydra-thumb-")
	if err != nil {
		return nil, fmt.Errorf("cannot create preview folder: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	out := filepath.Join(dir, "thumb.webp")

	vf := fmt.Sprintf("fps=%d,scale=%d:-2:flags=fast_bilinear", fps, width)

	args := []string{"-y", "-nostdin", "-loglevel", "error"}
	if isRemote(o.URL) {
		args = append(args, "-rw_timeout", "20000000")
		// Credentials the page used, so token-gated CDNs still serve the frames.
		args = append(args, ffmpegHeaderArgs(o.Headers)...)
		proxyArgs, closeRelay, err := ffmpegProxyArgs(o.Proxy)
		if err != nil {
			return nil, err
		}
		defer closeRelay()
		args = append(args, proxyArgs...)
	}
	if start > 0 {
		// Input-position seek (before -i) is the fast one: it skips segments.
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', 2, 64))
	}
	args = append(args,
		"-i", o.URL,
		"-t", strconv.FormatFloat(secs, 'f', 2, 64),
		"-an",
		"-vf", vf,
		"-frames:v", strconv.Itoa(fps*int(secs+0.5)+2),
		"-c:v", "libwebp",
		"-loop", "0",
		"-q:v", "45",
		out,
	)

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := command(ctx, ff.Path, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("preview: %w", ctx.Err())
		}
		msg := firstLine(strings.TrimSpace(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("ffmpeg could not read this stream: %s", msg)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("preview was not produced: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("preview came out empty")
	}
	if o.MaxBytes > 0 && len(data) > o.MaxBytes {
		return nil, fmt.Errorf("preview too large (%d KB)", len(data)/1024)
	}
	return data, nil
}
