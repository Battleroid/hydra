package extract

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// cand is a candidate plus everything validation learned about it.
type cand struct {
	core.Candidate
	u          *url.URL
	stage      string       // Resolved.Resolver if this wins
	hdr        core.Headers // headers to send (Referer fixed across hops)
	cookieSite string       // site Cookie/Authorization belong to
	structural bool         // from <video>/<source>/og/JSON-LD/data-*, not a regex
	clientHint bool
	typeHint   string // MIME type from a type attribute

	done     bool // validated (accepted or not)
	rejected bool
	drm      bool
	final    string
	ctype    string
	magic    string
	sent     core.Headers // headers that went out on the final hop
	manifest *Manifest
	variant  *Variant
	audio    *Variant
	probe    *ProbeInfo
	duration float64
	fps      float64
	bw       int
}

func (c *cand) reject(format string, args ...any) {
	c.rejected = true
	c.Accepted = false
	c.Reason = fmt.Sprintf(format, args...)
}

func (c *cand) accept(format string, args ...any) {
	c.rejected = false
	c.Accepted = true
	c.Reason = fmt.Sprintf(format, args...)
}

func (c *cand) isManifest() bool { return c.Kind == core.KindHLS || c.Kind == core.KindDASH }

// hasVideo reports whether a direct file is known or likely to carry video.
func (c *cand) hasVideo() bool {
	if c.probe != nil {
		return c.probe.VCodec != ""
	}
	if strings.HasPrefix(c.ctype, "audio/") {
		return false
	}
	switch c.magic {
	case "mp4", "fmp4", "ts", "webm", "mkv", "flv":
		return true
	}
	return false
}

// good is the early-stop rule: an accepted manifest, or an accepted direct
// file of at least 1 MB with video.
func (c *cand) good() bool {
	if !c.Accepted {
		return false
	}
	if c.isManifest() {
		return true
	}
	return c.Size >= minGoodDirect && c.hasVideo()
}

func (c *cand) fill(res *core.Resolved) {
	res.Kind = c.Kind
	res.URL = c.final
	res.Headers = c.sent
	res.Width, res.Height = c.Width, c.Height
	res.FPS = c.fps
	res.Duration = c.duration
	res.Resolver = c.stage
	if c.Kind == core.KindDirect {
		res.Size = c.Size
	}
	if c.Kind == core.KindHLS && c.manifest != nil && c.manifest.Master && c.variant != nil {
		res.VideoURL = c.variant.URL
		if c.audio != nil {
			res.AudioURL = c.audio.URL
		}
	}
	res.Ext = c.ext()
}

var ctypeExt = map[string]string{
	"video/mp4":        "mp4",
	"video/x-m4v":      "mp4",
	"video/webm":       "webm",
	"video/x-matroska": "mkv",
	"video/quicktime":  "mov",
	"video/x-flv":      "flv",
	"video/mp2t":       "mp4",
	"audio/mp4":        "m4a",
	"audio/x-m4a":      "m4a",
	"audio/mpeg":       "mp3",
	"audio/webm":       "webm",
	"audio/ogg":        "ogg",
}

// ext is the output extension: mp4 for manifests and TS, else what the
// content type, magic bytes or path say.
func (c *cand) ext() string {
	if c.isManifest() {
		return "mp4"
	}
	if x, ok := ctypeExt[c.ctype]; ok {
		return x
	}
	switch c.magic {
	case "webm":
		return "webm"
	case "mkv":
		return "mkv"
	case "flv":
		return "flv"
	case "ts", "mp4", "fmp4":
		return "mp4"
	}
	if u, err := url.Parse(c.final); err == nil {
		switch x := extOf(u); x {
		case "ts", "m4v", "":
			return "mp4"
		default:
			return x
		}
	}
	return "mp4"
}

// mediaExts are the path extensions a URL must end with to be a candidate.
var mediaExts = map[string]string{
	"m3u8": core.KindHLS,
	"mpd":  core.KindDASH,
	"mp4":  core.KindDirect,
	"m4v":  core.KindDirect,
	"webm": core.KindDirect,
	"mov":  core.KindDirect,
	"mkv":  core.KindDirect,
	"flv":  core.KindDirect,
	"ts":   core.KindDirect,
}

// extOf returns the media extension the URL path ends with, or "". A single
// trailing slash is tolerated because KVS get_file URLs end in ".mp4/"
// (a deliberate loosening of the "path ends in" rule; ".mp4/x.jpg" still
// fails).
func extOf(u *url.URL) string {
	if u == nil {
		return ""
	}
	p := strings.TrimSuffix(u.Path, "/")
	x := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
	if _, ok := mediaExts[x]; ok {
		return x
	}
	return ""
}

func kindFromExt(x string) string { return mediaExts[x] }

// kindFromType maps a MIME type (from a type attribute or Content-Type).
func kindFromType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	switch {
	case t == "application/vnd.apple.mpegurl" || t == "application/x-mpegurl" || t == "audio/mpegurl" || t == "audio/x-mpegurl":
		return core.KindHLS
	case t == "application/dash+xml":
		return core.KindDASH
	case strings.HasPrefix(t, "video/") || strings.HasPrefix(t, "audio/"):
		return core.KindDirect
	}
	return ""
}
