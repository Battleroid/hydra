package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/config"
	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/extract"
	"github.com/Battleroid/hls-hydra/internal/media"
	"github.com/Battleroid/hls-hydra/internal/queue"
	"github.com/Battleroid/hls-hydra/internal/router"
	"github.com/Battleroid/hls-hydra/internal/settings"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// This file adapts the packages to each other. Each package defines the
// small interface it needs; nothing here holds logic beyond translation.

/* --- router → queue ------------------------------------------------- */

// liveFunc returns the live runtime settings: settings.Manager.Get in the
// server, a fixed set in tests. The adapters call it per job, so a change on
// the settings page applies to the next job without a restart.
type liveFunc func() settings.Values

// fixedLive is the settings a config implies, for tests and tools.
func fixedLive(cfg config.Config) liveFunc {
	v := settings.Defaults()
	v.Jobs, v.PerHost = max(cfg.Concurrency, 1), max(cfg.PerHost, 1)
	v.Segments, v.BandwidthKiB = max(cfg.SegmentConc, 1), cfg.BandwidthKiB
	if cfg.PoolDefault != "" {
		v.PoolDefault = cfg.PoolDefault
	}
	if cfg.PoolDirect != "" {
		v.PoolDirect = cfg.PoolDirect
	} else {
		v.PoolDirect = settings.DirectNever // a zero config keeps the old behaviour
	}
	if cfg.PoolSpread > 0 {
		v.PoolSpread = cfg.PoolSpread
	}
	if cfg.PoolPerProxy > 0 {
		v.PoolPerProxy = cfg.PoolPerProxy
	}
	return func() settings.Values { return v }
}

// routerAdapter applies the global pool default (the pool.default setting,
// HYDRA_POOL_DEFAULT) to rules without a pool: key, and the direct setting to
// rules without a direct: key. A rule with its own proxy: keeps it under a
// default of single (single would replace that proxy for everything); under
// a default of spread it resolves through its proxy and spreads only the
// pieces.
func routerAdapter(eng *router.Engine, live liveFunc) queue.Router {
	return func(u *url.URL, title string, vars map[string]string) (*queue.Route, error) {
		m, err := eng.Match(u, title, vars)
		if err != nil {
			return nil, err
		}
		v := live()
		pool := m.Pool
		if pool == "" {
			pool = v.PoolDefault
			if m.Proxy != "" && pool == router.PoolSingle {
				pool = router.PoolOff
			}
		}
		direct := m.Direct
		if direct == "" {
			direct = v.PoolDirect
		}
		r := &queue.Route{Rule: m.Rule, Proxy: m.Proxy, Pool: pool, Direct: direct, Overwrite: m.Overwrite}
		if m.Quality != (core.Quality{}) {
			q := m.Quality
			r.Quality = &q
		}
		r.Render = func(extra map[string]string) (string, error) {
			mm := m
			if d, f := extra["dest"], extra["filename"]; d != "" || f != "" {
				mm = m.WithOverrides(d, f)
			}
			return mm.Render(extra)
		}
		return r, nil
	}
}

/* --- extract → queue ------------------------------------------------ */

func extractHooks() extract.Hooks {
	conv := func(vs []media.Variant) []extract.Variant {
		out := make([]extract.Variant, len(vs))
		for i, v := range vs {
			out[i] = extract.Variant{URL: v.URL, Bandwidth: v.Bandwidth, Width: v.Width, Height: v.Height, FPS: v.FPS, Codecs: v.Codecs}
		}
		return out
	}
	man := func(m *media.Manifest, err error) (*extract.Manifest, error) {
		if err != nil {
			return nil, err
		}
		return &extract.Manifest{
			Kind: m.Kind, Master: m.Master, Variants: conv(m.Variants), Audio: conv(m.Audio),
			Duration: m.Duration, Live: m.Live, DRM: m.DRM, Encryption: m.Encryption,
		}, nil
	}
	return extract.Hooks{
		HTTPClient:  media.NewHTTPClient,
		InspectHLS:  func(body, base string) (*extract.Manifest, error) { return man(media.InspectHLS(body, base)) },
		InspectDASH: func(body []byte, base string) (*extract.Manifest, error) { return man(media.InspectDASH(body, base)) },
		Probe: func(ctx context.Context, u string, h core.Headers, proxy string) (*extract.ProbeInfo, error) {
			p, err := media.Probe(ctx, u, h, proxy)
			if err != nil {
				return nil, err
			}
			return &extract.ProbeInfo{Duration: p.Duration, Width: p.Width, Height: p.Height, FPS: p.FPS, Format: p.Format, VCodec: p.VCodec, ACodec: p.ACodec}, nil
		},
	}
}

func resolverAdapter(cfg config.Config, hooks extract.Hooks) queue.Resolver {
	return func(ctx context.Context, req core.Request, proxy string, q core.Quality, logf func(level, msg string)) (*core.Resolved, error) {
		if proxy == "" {
			proxy = cfg.Proxy
		}
		// One extractor per call so its log lines land in this job's log.
		ex := extract.New(extract.Options{
			Hooks: hooks, Proxy: proxy, Quality: q, BrowserURL: cfg.BrowserURL,
			YtDlpPath: cfg.YtDlp, Timeout: cfg.ResolveTimeout,
			Logf: func(level, format string, args ...any) { logf(level, fmt.Sprintf(format, args...)) },
		})
		req.Quality = q
		return ex.Resolve(ctx, req)
	}
}

/* --- media → queue -------------------------------------------------- */

type download struct {
	j    *media.Job
	root string
	pool *poolSession // single mode: download outcomes feed the lease
}

func (d *download) Run(ctx context.Context) (queue.DownloadResult, error) {
	start := time.Now()
	res, err := d.j.Run(ctx)
	if d.pool != nil {
		d.pool.reportDownload(res.Size, time.Since(start), err)
	}
	if err != nil {
		return queue.DownloadResult{}, err
	}
	rel, err := filepath.Rel(d.root, res.Path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return queue.DownloadResult{}, fmt.Errorf("download landed outside the library: %s", res.Path)
	}
	return queue.DownloadResult{RelPath: filepath.ToSlash(rel), Size: res.Size, Skipped: res.Skipped}, nil
}
func (d *download) Pause() { d.j.Pause() }

// Pieces is the download's piece map (queue.PieceMaps).
func (d *download) Pieces() queue.PieceMaps { return d.j.Pieces() }
func (d *download) Resume()                 { d.j.Resume() }

// spreadPieceSize overrides the spread part size (tests: the fixtures are
// smaller than one 4 MiB part). 0 = automatic.
var spreadPieceSize int64

func downloaderAdapter(cfg config.Config, live liveFunc) queue.Downloader {
	return func(id string, in queue.DownloadInput, sink queue.Sink) queue.Download {
		r := in.Resolved
		rel := in.RelPath
		ext := strings.TrimPrefix(path.Ext(rel), ".")
		if ext == "" {
			ext = r.Ext
		}
		stem := strings.TrimSuffix(path.Base(rel), "."+ext)
		proxy := in.Proxy
		if proxy == "" {
			proxy = cfg.Proxy
		}
		spec := media.Spec{
			Kind: r.Kind, URL: r.URL, Headers: r.Headers,
			VideoURL: r.VideoURL, AudioURL: r.AudioURL, RepID: r.RepID, AudioRep: r.AudioRep, PeriodID: r.PeriodID,
			Quality:   in.Quality,
			OutputDir: filepath.Join(cfg.Library, filepath.FromSlash(path.Dir(rel))),
			Filename:  stem, Ext: ext, Overwrite: in.Overwrite, Title: r.Title,
			Proxy:              proxy,
			SegmentConcurrency: live().Segments,
			SkipAds:            in.SkipAds,
			EmbedSubtitles:     true,
			Duration:           r.Duration,
		}
		d := &download{root: cfg.Library}
		if ps, ok := in.Pool.(*poolSession); ok {
			// Pieces go over the leased proxies: several (spread) or the one
			// that also carries the manifests (single, via spec.Proxy), or
			// over the job's own route (a direct session).
			spec.Pieces = ps.pieces
			spec.PieceSize = spreadPieceSize
			// Spread: what the proxies cannot carry goes direct. Single
			// leaves the pool as a whole instead (the queue re-resolves).
			spec.DirectFallback = ps.mode == queue.PoolSpread && ps.direct != queue.DirectNever
			if ps.single != nil {
				spec.SegmentConcurrency = min(max(spec.SegmentConcurrency, 1), ps.perProxy)
				d.pool = ps
			}
		}
		d.j = media.NewJob(id, spec, sink)
		return d
	}
}

// isExpired: the media URL stopped working in a way a fresh one may fix.
func isExpired(err error) bool {
	var he *media.HTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
			return true
		}
	}
	return false
}

// isPermanent: retrying cannot help.
func isPermanent(err error) bool {
	return errors.Is(err, media.ErrDRM) || errors.Is(err, extract.ErrDRM) || errors.Is(err, core.ErrInvalid)
}

/* --- store → web ---------------------------------------------------- */

type tokens struct{ ts *store.TokenService }

func toWebToken(t store.TokenInfo) web.Token {
	return web.Token{ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedAt: t.CreatedAt, LastUsed: t.LastUsed, FromEnv: t.FromEnv}
}

func (t tokens) List(ctx context.Context) ([]web.Token, error) {
	list, err := t.ts.List(ctx)
	out := make([]web.Token, len(list))
	for i, x := range list {
		out[i] = toWebToken(x)
	}
	return out, err
}

func (t tokens) Create(ctx context.Context, name string) (string, web.Token, error) {
	p, info, err := t.ts.Create(ctx, name)
	return p, toWebToken(info), err
}

func (t tokens) Revoke(ctx context.Context, id string) error { return t.ts.Revoke(ctx, id) }

func (t tokens) Check(ctx context.Context, plain string) (web.Token, error) {
	info, err := t.ts.Check(ctx, plain)
	return toWebToken(info), err
}

/* --- system info ---------------------------------------------------- */

type system struct {
	cfg     config.Config
	live    liveFunc
	version string
	ytdlp   string
}

func newSystem(cfg config.Config, live liveFunc, version string) *system {
	s := &system{cfg: cfg, live: live, version: version}
	if bin := cfg.YtDlp; bin != "-" {
		if bin == "" {
			bin = "yt-dlp"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, bin, "--version").Output(); err == nil {
			s.ytdlp = strings.TrimSpace(string(out))
		}
	}
	return s
}

func (s *system) Info(ctx context.Context) web.SystemInfo {
	info := web.SystemInfo{
		Version: s.version, FFmpeg: media.FFmpegVersion(), YtDlp: s.ytdlp, Proxy: redactProxy(s.cfg.Proxy),
		LibraryRoot: s.cfg.Library, Concurrency: s.live().Jobs, PerHost: s.live().PerHost, PublicURL: s.cfg.PublicURL,
	}
	if s.cfg.BrowserURL != "" {
		info.Browser = browserStatus(ctx, s.cfg.BrowserURL)
	}
	return info
}

// browserStatus asks the DevTools endpoint for its version.
func browserStatus(ctx context.Context, wsURL string) string {
	u, err := url.Parse(wsURL)
	if err != nil {
		return "bad HYDRA_BROWSER_URL"
	}
	u.Scheme = "http"
	u.Path = "/json/version"
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "unreachable: " + err.Error()
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return "connected"
}

func redactProxy(p string) string {
	u, err := url.Parse(p)
	if err != nil || p == "" {
		return p
	}
	if u.User != nil {
		u.User = url.User("…")
	}
	return u.String()
}

// discardWork removes the work folder a failed attempt kept beside the
// job's destination for resuming (queue: Delete, Cancel).
func discardWork(cfg config.Config) func(*core.Job) {
	return func(j *core.Job) {
		if j.DestPath == "" {
			return
		}
		media.DiscardWorkDir(filepath.Join(cfg.Library, filepath.FromSlash(path.Dir(j.DestPath))), j.ID)
	}
}
