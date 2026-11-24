package extract

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"sync"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Found is a media URL a stage or site resolver discovered. It is only a
// candidate: it still goes through validation and ranking.
type Found struct {
	URL        string
	Kind       string        // hls | dash | direct | "" (decided by validation)
	Headers    *core.Headers // overrides; empty fields default from the request
	Source     string        // detail appended to the stage, e.g. "api"
	Structural bool          // came from page structure or an API, not a regex
	Title      string        // optional page title
	Width      int           // optional, when known without probing
	Height     int
}

// SiteResolver is a site plugin. Match must be cheap and narrow; Resolve may
// make requests through env.
type SiteResolver interface {
	Name() string
	Match(u *url.URL) bool
	Resolve(ctx context.Context, env *Env, req core.Request) ([]Found, error)
}

var (
	regMu    sync.RWMutex
	registry []SiteResolver
)

// Register adds a site resolver. Resolvers are tried in registration order.
func Register(r SiteResolver) {
	regMu.Lock()
	registry = append(registry, r)
	regMu.Unlock()
}

func resolversFor(u *url.URL) []SiteResolver {
	regMu.RLock()
	defer regMu.RUnlock()
	var out []SiteResolver
	for _, r := range registry {
		if r.Match(u) {
			out = append(out, r)
		}
	}
	return out
}

// Env is what a site resolver gets to work with.
type Env struct {
	// Headers are the client's headers with the UA defaulted.
	Headers core.Headers
	Proxy   string
	Quality core.Quality
	Logf    func(level, format string, args ...any)
	run     *run
}

// Get GETs u with the request's headers (Referer = referer, or the page
// when empty; cookies only to the page's site), following redirects by
// hand. The caller closes the body.
func (env *Env) Get(ctx context.Context, u, referer string) (*http.Response, error) {
	h := env.Headers
	h.Referer = referer
	if h.Referer == "" {
		h.Referer = env.run.page.String()
	}
	f, err := do(ctx, env.run.client, u, h, siteOf(env.run.page.Host), map[string]string{"Accept": "*/*"})
	if err != nil {
		return nil, err
	}
	return f.resp, nil
}

// Fetch is Get plus reading at most 5 MB of the body.
func (env *Env) Fetch(ctx context.Context, u, referer string) ([]byte, int, error) {
	resp, err := env.Get(ctx, u, referer)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize))
	return b, resp.StatusCode, err
}

// fromFound converts a Found into a candidate for stage.
func (r *run) fromFound(f Found, stage, referer string) *cand {
	src := stage
	if f.Source != "" {
		src += ":" + f.Source
	}
	c := r.newCand(f.URL, src, stage, f.Headers, referer)
	if f.Kind != "" {
		c.Kind = f.Kind
	}
	c.structural = f.Structural
	c.Width, c.Height = f.Width, f.Height
	if f.Title != "" {
		r.setTitle(f.Title)
	}
	return c
}

func (r *run) siteStage(ctx context.Context) []*cand {
	var out []*cand
	for _, sr := range resolversFor(r.page) {
		env := &Env{Headers: r.base, Proxy: r.e.opts.Proxy, Quality: r.quality, Logf: r.e.opts.Logf, run: r}
		found, err := sr.Resolve(ctx, env, r.req)
		if err != nil {
			r.e.logf("warn", "extract: site %s: %v", sr.Name(), err)
		}
		for _, f := range found {
			if c := r.add(r.fromFound(f, stageSite+sr.Name(), "")); c != nil {
				out = append(out, c)
			}
		}
	}
	return out
}
