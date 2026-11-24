// Package extract turns a page URL (plus whatever media the client saw) into
// one concrete, verified thing to download.
//
// Resolve runs stages in order (hints, site resolvers, static HTML, headless
// browser, yt-dlp), validates every candidate with a small ranged GET that
// carries the headers a browser would send, and ranks what survived. Every
// candidate considered, accepted or not, is reported in Resolved.Candidates.
//
// Resolve does no caching: signed media URLs expire, so callers re-resolve at
// job start and on every retry.
package extract

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Sentinel errors. Resolve wraps them; compare with errors.Is.
var (
	// ErrNoMedia means no candidate survived validation.
	ErrNoMedia = errors.New("no playable media found")
	// ErrDRM means the only valid candidates are DRM-protected.
	ErrDRM = errors.New("media is DRM-protected")
)

// Variant is one rendition in a manifest.
type Variant struct {
	URL       string
	Bandwidth int
	Width     int
	Height    int
	FPS       float64
	Codecs    string
}

// Manifest is what the media package's inspectors report about an HLS
// playlist or DASH MPD.
type Manifest struct {
	Kind       string // hls | dash
	Master     bool
	Variants   []Variant
	Audio      []Variant
	Duration   float64
	Live       bool
	DRM        bool
	Encryption string
}

// ProbeInfo is what ffprobe reports about a direct file.
type ProbeInfo struct {
	Duration      float64
	Width, Height int
	FPS           float64
	Format        string
	VCodec        string
	ACodec        string
}

// Hooks are capabilities injected from the media package. Any nil hook falls
// back to a minimal built-in (Probe is simply skipped).
type Hooks struct {
	HTTPClient  func(proxy string) (*http.Client, error)
	InspectHLS  func(body, baseURL string) (*Manifest, error)
	InspectDASH func(body []byte, baseURL string) (*Manifest, error)
	Probe       func(ctx context.Context, url string, h core.Headers, proxy string) (*ProbeInfo, error)
}

// Options configure an Extractor.
type Options struct {
	Hooks      Hooks
	Proxy      string // "" = direct
	Quality    core.Quality
	BrowserURL string        // ws://chrome:9222 for a headless-shell sidecar; "" = disabled
	YtDlpPath  string        // "" = look up yt-dlp on PATH; "-" = disabled
	Timeout    time.Duration // overall budget per Resolve, default 90s
	Logf       func(level, format string, args ...any)
}

// Extractor resolves requests. It is safe for concurrent use.
type Extractor struct {
	opts    Options
	browser browserDriver
	ytdlp   string // resolved path, "" = disabled

	mu      sync.Mutex
	clients map[string]*http.Client // proxy -> default client (no hook)
}

// Stage names, used as Resolved.Resolver and as Candidate.Source prefixes.
const (
	StageHint    = "hint"
	StagePage    = "page"
	StageHTML    = "html"
	StageBrowser = "browser"
	StageYtDlp   = "ytdlp"
	stageSite    = "site:"
)

// DefaultUserAgent is sent when the client supplied none.
const DefaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0"

const (
	defaultTimeout   = 90 * time.Second
	validateTimeout  = 25 * time.Second
	validateParallel = 4
	pageTimeout      = 20 * time.Second
	browserTimeout   = 35 * time.Second
	minGoodDirect    = 1 << 20
	minDirect        = 256 << 10
	shortDuration    = 15.0
)

// New builds an Extractor.
func New(opts Options) *Extractor {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.Logf == nil {
		opts.Logf = func(string, string, ...any) {}
	}
	e := &Extractor{opts: opts, clients: map[string]*http.Client{}}
	if opts.BrowserURL != "" {
		e.browser = &chromedpDriver{url: opts.BrowserURL}
	}
	e.ytdlp = lookupYtDlp(opts.YtDlpPath)
	return e
}

// run is the state of one Resolve call.
type run struct {
	e       *Extractor
	req     core.Request
	page    *url.URL
	client  *http.Client
	quality core.Quality
	base    core.Headers // client headers with the UA defaulted

	mu      sync.Mutex
	cands   []*cand
	pageErr string // why the page itself could not be fetched, for the error message
	seen    map[string]*cand
	title   string
}

// Resolve finds the best verified media for req. On ErrNoMedia or ErrDRM the
// returned Resolved is still non-nil and carries Title and Candidates, so the
// caller can show why nothing was picked.
func (e *Extractor) Resolve(ctx context.Context, req core.Request) (*core.Resolved, error) {
	page, err := url.Parse(strings.TrimSpace(req.PageURL))
	if err != nil || (page.Scheme != "http" && page.Scheme != "https") || page.Host == "" {
		return nil, fmt.Errorf("%w: pageUrl %q is not an http(s) URL", core.ErrInvalid, req.PageURL)
	}
	ctx, cancel := context.WithTimeout(ctx, e.opts.Timeout)
	defer cancel()

	client, err := e.httpClient()
	if err != nil {
		return nil, fmt.Errorf("extract: http client: %w", err)
	}
	q := req.Quality
	if q == (core.Quality{}) {
		q = e.opts.Quality
	}
	r := &run{
		e: e, req: req, page: page, client: client, quality: q,
		base: req.Headers, seen: map[string]*cand{},
	}
	if r.base.UserAgent == "" {
		r.base.UserAgent = DefaultUserAgent
	}

	stages := []struct {
		name string
		fn   func(context.Context) []*cand
	}{
		{StageHint, r.hintStage},
		{"site", r.siteStage},
		{StageHTML, r.htmlStage},
		{StageBrowser, r.browserStage},
		{StageYtDlp, r.ytdlpStage},
	}
	for _, st := range stages {
		if ctx.Err() != nil {
			e.logf("warn", "extract: budget exhausted before stage %s", st.name)
			break
		}
		added := st.fn(ctx)
		if len(added) == 0 {
			continue
		}
		r.validateAll(ctx, added)
		if best := r.rank(); best != nil && best.good() {
			e.logf("info", "extract: %s found %s (%s), stopping", st.name, best.URL, best.Kind)
			break
		}
	}
	return r.result()
}

func (e *Extractor) logf(level, format string, args ...any) { e.opts.Logf(level, format, args...) }

// add registers a candidate unless its URL was already considered. It
// returns nil for duplicates.
func (r *run) add(c *cand) *cand {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.seen[c.URL]; ok {
		// A later sighting can still upgrade how much we trust it.
		old.structural = old.structural || c.structural
		old.clientHint = old.clientHint || c.clientHint
		return nil
	}
	r.seen[c.URL] = c
	r.cands = append(r.cands, c)
	return c
}

func (r *run) setTitle(t string) {
	t = strings.TrimSpace(t)
	r.mu.Lock()
	if r.title == "" {
		r.title = t
	}
	r.mu.Unlock()
}

// newCand builds a candidate with headers defaulted from the request:
// Referer is the page (unless given), UA the client's or ours, and the
// client's cookies, which belong to the page's site.
func (r *run) newCand(rawURL, source, stage string, h *core.Headers, referer string) *cand {
	c := &cand{stage: stage}
	c.Source = source
	u, err := r.page.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		c.URL = rawURL
		c.reject("unparseable URL: %v", err)
		return c
	}
	u.Fragment = ""
	c.URL = u.String()
	c.u = u
	if referer == "" {
		referer = r.page.String()
	}
	c.hdr = core.Headers{Referer: referer, UserAgent: r.base.UserAgent, Cookie: r.base.Cookie, Authorization: r.base.Authorization}
	c.cookieSite = siteOf(r.page.Host)
	if h != nil {
		if h.Cookie != "" {
			c.cookieSite = siteOf(u.Host)
		}
		c.hdr = h.Merge(c.hdr)
	}
	c.Kind = kindFromExt(extOf(u))
	return c
}

func (r *run) hintStage(context.Context) []*cand {
	var out []*cand
	for _, h := range r.req.Media {
		if strings.TrimSpace(h.URL) == "" {
			continue
		}
		c := r.newCand(h.URL, StageHint, StageHint, h.Headers, "")
		c.clientHint = true
		if h.Kind != "" && c.Kind == "" {
			c.Kind = h.Kind
		}
		if c = r.add(c); c != nil {
			out = append(out, c)
		}
	}
	if extOf(r.page) != "" {
		c := r.newCand(r.page.String(), StagePage, StagePage, nil, r.req.Headers.Referer)
		if c = r.add(c); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (r *run) result() (*core.Resolved, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	title := strings.TrimSpace(r.req.Title)
	if title == "" {
		title = r.title
	}
	res := &core.Resolved{Title: title}
	best := r.rankLocked()
	for _, c := range r.cands {
		res.Candidates = append(res.Candidates, c.Candidate)
	}
	if best == nil {
		for _, c := range r.cands {
			if c.drm {
				return res, fmt.Errorf("extract %s: %w", r.page, ErrDRM)
			}
		}
		if r.pageErr != "" {
			return res, fmt.Errorf("extract %s: %w (%d candidates considered; page fetch failed: %s)", r.page, ErrNoMedia, len(r.cands), r.pageErr)
		}
		return res, fmt.Errorf("extract %s: %w (%d candidates considered)", r.page, ErrNoMedia, len(r.cands))
	}
	best.fill(res)
	return res, nil
}

// notePageErr records why the requested page itself could not be fetched.
func (r *run) notePageErr(u, msg string) {
	if u != r.page.String() {
		return
	}
	r.mu.Lock()
	if r.pageErr == "" {
		r.pageErr = msg
	}
	r.mu.Unlock()
}
