package extract

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// The browser stage is split in two so the selection logic can be tested
// without Chrome: a browserDriver (chromedp in production) navigates and
// emits raw events, and a browserCollector decides what they mean.

type browserEventKind int

const (
	evRequest      browserEventKind = iota // request about to be sent (headers as the page set them)
	evRequestExtra                         // the headers actually sent, incl. Cookie
	evResponse                             // response headers received
	evCurrentSrc                           // a <video>/<audio> currentSrc read from the page
)

type browserEvent struct {
	Kind      browserEventKind
	RequestID string
	URL       string
	MimeType  string
	Status    int
	Headers   map[string]string
}

type browserNav struct {
	URL       string
	Referer   string
	UserAgent string
	Cookie    string
	Proxy     string        // Chrome --proxy-server syntax; "" = direct
	Wait      time.Duration // overall wait for media after navigation
}

type browserDriver interface {
	// Browse loads nav.URL, tries to start playback, and calls emit for
	// every network and currentSrc event until nav.Wait passes, done()
	// reports true, or ctx ends. emit may be called from any goroutine.
	Browse(ctx context.Context, nav browserNav, emit func(browserEvent), done func() bool) error
}

// segmentRE matches media segments and side files (video-grabber SEGMENT_RE,
// widened to catch init.mp4 / seg.ts style names).
var segmentRE = regexp.MustCompile(`(?i)(\.ts|\.m4s|\.aac|\.vtt|\.key|\.mp4a|\.m4v?f)(\?|$)|[/_-](seg|segment|chunk|frag|init)[-_0-9.]`)

const (
	browserWait      = 12 * time.Second
	browserAfterSeen = 2 * time.Second
)

type browserHit struct {
	url    string
	kind   string
	reqID  string
	source string
}

type browserCollector struct {
	mu           sync.Mutex
	now          func() time.Time
	reqHeaders   map[string]map[string]string // request ID -> headers (lower-case keys)
	extraHeaders map[string]map[string]string
	hits         []*browserHit
	seen         map[string]bool
	manifestAt   time.Time
}

func newBrowserCollector() *browserCollector {
	return &browserCollector{
		now:          time.Now,
		reqHeaders:   map[string]map[string]string{},
		extraHeaders: map[string]map[string]string{},
		seen:         map[string]bool{},
	}
}

func lowerKeys(h map[string]string) map[string]string {
	m := make(map[string]string, len(h))
	for k, v := range h {
		m[strings.ToLower(k)] = v
	}
	return m
}

func (b *browserCollector) emit(ev browserEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch ev.Kind {
	case evRequest:
		if ev.RequestID != "" {
			old := b.reqHeaders[ev.RequestID]
			nh := lowerKeys(ev.Headers)
			for k, v := range old {
				if _, ok := nh[k]; !ok {
					nh[k] = v
				}
			}
			b.reqHeaders[ev.RequestID] = nh
		}
	case evRequestExtra:
		if ev.RequestID != "" {
			b.extraHeaders[ev.RequestID] = lowerKeys(ev.Headers)
		}
	case evResponse:
		kind := classifyResponse(ev.URL, ev.MimeType, ev.Status)
		if kind == "" {
			return
		}
		b.addHit(&browserHit{url: ev.URL, kind: kind, reqID: ev.RequestID, source: "network"})
	case evCurrentSrc:
		u, err := url.Parse(ev.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return // blob:, data:, mediasource: say nothing about the URL
		}
		b.addHit(&browserHit{url: ev.URL, kind: kindFromExt(extOf(u)), source: "currentSrc"})
	}
}

func (b *browserCollector) addHit(h *browserHit) {
	if b.seen[h.url] {
		return
	}
	b.seen[h.url] = true
	b.hits = append(b.hits, h)
	if (h.kind == core.KindHLS || h.kind == core.KindDASH) && b.manifestAt.IsZero() {
		b.manifestAt = b.now()
	}
}

// classifyResponse decides whether a response is a candidate: manifests by
// MIME type or extension, media files by MIME type or extension, never
// segments, blobs or failed requests.
func classifyResponse(raw, mimeType string, status int) string {
	if status != 0 && (status < 200 || status > 299) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	byType := kindFromType(mimeType)
	byExt := kindFromExt(extOf(u))
	if byType == core.KindHLS || byType == core.KindDASH {
		return byType
	}
	if byExt == core.KindHLS || byExt == core.KindDASH {
		return byExt
	}
	if segmentRE.MatchString(u.Path) {
		return ""
	}
	if byType == core.KindDirect || byExt == core.KindDirect {
		return core.KindDirect
	}
	return ""
}

// done reports whether a manifest has been seen long enough ago that more
// waiting is unlikely to help.
func (b *browserCollector) done() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.manifestAt.IsZero() && b.now().Sub(b.manifestAt) >= browserAfterSeen
}

// found returns the hits with the headers the browser sent for each,
// manifests first.
func (b *browserCollector) found(pageURL, ua string) []Found {
	b.mu.Lock()
	defer b.mu.Unlock()
	var manifests, rest []Found
	for _, h := range b.hits {
		hdr := core.Headers{Referer: pageURL, UserAgent: ua}
		if h.reqID != "" {
			sent := map[string]string{}
			for k, v := range b.reqHeaders[h.reqID] {
				sent[k] = v
			}
			for k, v := range b.extraHeaders[h.reqID] {
				sent[k] = v
			}
			if v := sent["referer"]; v != "" {
				hdr.Referer = v
			}
			if v := sent["user-agent"]; v != "" {
				hdr.UserAgent = v
			}
			hdr.Origin = sent["origin"]
			hdr.Cookie = sent["cookie"]
			hdr.Authorization = sent["authorization"]
		}
		f := Found{URL: h.url, Kind: h.kind, Headers: &hdr, Source: h.source, Structural: true}
		if h.kind == core.KindHLS || h.kind == core.KindDASH {
			manifests = append(manifests, f)
		} else {
			rest = append(rest, f)
		}
	}
	return append(manifests, rest...)
}

func (r *run) browserStage(ctx context.Context) []*cand {
	if r.e.browser == nil {
		return nil
	}
	bctx, cancel := context.WithTimeout(ctx, browserTimeout)
	defer cancel()
	col := newBrowserCollector()
	nav := browserNav{URL: r.page.String(), Referer: r.req.Headers.Referer, UserAgent: r.base.UserAgent, Cookie: r.base.Cookie, Proxy: r.e.opts.Proxy, Wait: browserWait}
	if err := r.e.browser.Browse(bctx, nav, col.emit, col.done); err != nil {
		r.e.logf("warn", "extract: browser: %v", err)
	}
	var out []*cand
	for _, f := range col.found(r.page.String(), r.base.UserAgent) {
		c := r.fromFound(f, StageBrowser, "")
		// Cookies the browser sent belong to the host it sent them to.
		if f.Headers != nil && f.Headers.Cookie != "" && c.u != nil {
			c.cookieSite = siteOf(c.u.Host)
		}
		if c = r.add(c); c != nil {
			out = append(out, c)
		}
	}
	return out
}
