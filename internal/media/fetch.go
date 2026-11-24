package media

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// bom is the UTF-8 byte order mark some servers put before text bodies.
const bom = "\xef\xbb\xbf"

const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:128.0) Gecko/20100101 Firefox/128.0"

/* ------------------------------------------------------------------ */
/* rate limiting                                                       */
/* ------------------------------------------------------------------ */

// rateLimiter is a token bucket shared by every connection in one job, so the
// configured ceiling applies to the download as a whole rather than per stream.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second; <= 0 disables limiting
	burst  float64
	tokens float64
	last   time.Time
}

func newRateLimiter(bytesPerSec float64) *rateLimiter {
	if bytesPerSec <= 0 {
		return nil
	}
	return &rateLimiter{
		rate:   bytesPerSec,
		burst:  math.Max(bytesPerSec, 64*1024),
		tokens: bytesPerSec,
		last:   time.Now(),
	}
}

// global is the server-wide cap shared by every job (SetBandwidthLimit);
// its rate changes live, and 0 turns it off.
var global = &rateLimiter{last: time.Now()}

// SetBandwidthLimit caps the bytes every download together reads, in KiB/s;
// 0 removes the cap. It applies at once, to running downloads too.
func SetBandwidthLimit(kibps int) {
	global.mu.Lock()
	defer global.mu.Unlock()
	rate := float64(max(kibps, 0)) * 1024
	if rate == global.rate {
		return
	}
	global.rate = rate
	global.burst = math.Max(rate/4, 64*1024)
	global.tokens = math.Min(global.tokens, global.burst)
	global.last = time.Now()
}

// BandwidthLimit is the live cap in KiB/s (0 = none).
func BandwidthLimit() int {
	global.mu.Lock()
	defer global.mu.Unlock()
	return int(global.rate / 1024)
}

func (r *rateLimiter) wait(ctx context.Context, n int) error {
	if r == nil || n <= 0 {
		return nil
	}
	for {
		r.mu.Lock()
		if r.rate <= 0 { // the global cap can be lifted while a reader waits
			r.mu.Unlock()
			return nil
		}
		now := time.Now()
		r.tokens = math.Min(r.burst, r.tokens+now.Sub(r.last).Seconds()*r.rate)
		r.last = now
		// A read larger than the bucket is paid for a bucketful at a time,
		// or it could never fit.
		need := math.Min(float64(n), r.burst)
		if r.tokens >= need {
			r.tokens -= need
			n -= int(need)
			r.mu.Unlock()
			if n <= 0 {
				return nil
			}
			continue
		}
		deficit := need - r.tokens
		delay := time.Duration(deficit / r.rate * float64(time.Second))
		r.mu.Unlock()

		// Short naps, so a changed (or lifted) cap applies to waiting readers.
		delay = min(max(delay, time.Millisecond), 250*time.Millisecond)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

/* ------------------------------------------------------------------ */
/* HTTP client                                                         */
/* ------------------------------------------------------------------ */

// testTLS replaces the TLS client config of every transport (tests trust a
// local CA with it). nil in production.
var testTLS *tls.Config

// newTransport builds a proxy-aware transport. "" means direct: environment
// proxies are deliberately ignored.
func newTransport(proxy string) (*http.Transport, error) {
	pc, err := parseProxy(proxy)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:           directDialer.DialContext,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if testTLS != nil {
		transport.TLSClientConfig = testTLS.Clone()
	}
	switch {
	case pc == nil:
	case pc.kind == "http":
		transport.Proxy = http.ProxyURL(pc.u)
	default:
		transport.DialContext = pc.DialContext
	}
	return transport, nil
}

// NewProxyTransport returns a transport that goes through proxy (see
// Spec.Proxy; "" = direct) and never falls back to direct. The caller owns it
// and should CloseIdleConnections when done.
func NewProxyTransport(proxy string) (*http.Transport, error) { return newTransport(proxy) }

// NewHTTPClient returns a client that goes through proxy (see Spec.Proxy) and
// has a cookie jar. It has no overall timeout: a long segment on a slow line
// is legitimate, so callers bound requests with their context.
func NewHTTPClient(proxy string) (*http.Client, error) {
	transport, err := newTransport(proxy)
	if err != nil {
		return nil, err
	}
	jar, _ := cookiejar.New(nil)
	return &http.Client{Transport: transport, Jar: jar, CheckRedirect: keepBrowserHeaders}, nil
}

// redirectKeep are the headers carried onto every redirect hop, whatever the
// host: CDNs check Referer/Origin/User-Agent on the edge a manifest redirects
// to as well.
var redirectKeep = []string{"Referer", "Origin", "User-Agent"}

// redirectCreds follow net/http's domain rule: only to the original host or
// its subdomains. net/http also drops them for the rest of the chain once one
// hop leaves that domain, so a token bounce (site -> sso -> site) arrives
// without the cookie; they are put back whenever a hop is on the original
// domain again.
var redirectCreds = []string{"Cookie", "Authorization"}

// origHeadersKey carries the fetcher's own headers into CheckRedirect, so the
// restored values are the caller's and not ones the cookie jar appended.
type origHeadersKey struct{}

func keepBrowserHeaders(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	first := via[0]
	orig, ok := req.Context().Value(origHeadersKey{}).(http.Header)
	if !ok {
		orig = first.Header
	}
	for _, h := range redirectKeep {
		if v := orig.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if sameDomain(first.URL.Hostname(), req.URL.Hostname()) {
		for _, h := range redirectCreds {
			if v := orig.Get(h); v != "" && req.Header.Get(h) == "" {
				req.Header.Set(h, v)
			}
		}
	}
	return nil
}

// sameDomain reports whether dest is host or one of its subdomains.
func sameDomain(host, dest string) bool {
	host, dest = strings.ToLower(host), strings.ToLower(dest)
	return dest == host || (net.ParseIP(dest) == nil && strings.HasSuffix(dest, "."+host))
}

/* ------------------------------------------------------------------ */
/* fetcher                                                             */
/* ------------------------------------------------------------------ */

type fetcher struct {
	client  *http.Client
	headers core.Headers
	retries int
	backoff time.Duration
	limiter *rateLimiter

	// onBytes is called with every chunk length read through countingReader.
	onBytes func(int)
	// gate blocks while the job is paused.
	gate func(context.Context) error
	// creds, when set, says whether a URL may receive the Cookie and
	// Authorization headers (pool proxies: only HTTPS to the media's domain).
	creds func(*url.URL) bool
}

func newFetcher(h core.Headers, retries int, backoff time.Duration, limitKBps int, proxy string) (*fetcher, error) {
	client, err := NewHTTPClient(proxy)
	if err != nil {
		return nil, err
	}
	if retries < 0 {
		retries = 0
	}
	return &fetcher{
		client:  client,
		headers: h,
		retries: retries,
		backoff: backoff,
		limiter: newRateLimiter(float64(limitKBps) * 1024),
	}, nil
}

func (f *fetcher) request(ctx context.Context, method, rawURL, byteRange string) (*http.Request, error) {
	sendCreds := true
	if f.creds != nil {
		u, err := url.Parse(rawURL)
		sendCreds = err == nil && f.creds(u)
	}
	h := http.Header{}
	ua := f.headers.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	h.Set("User-Agent", ua)
	h.Set("Accept", "*/*")
	h.Set("Accept-Language", "en-US,en;q=0.9")
	if f.headers.Referer != "" {
		h.Set("Referer", f.headers.Referer)
	}
	if f.headers.Origin != "" {
		h.Set("Origin", f.headers.Origin)
	}
	if f.headers.Cookie != "" && sendCreds {
		h.Set("Cookie", f.headers.Cookie)
	}
	if f.headers.Authorization != "" && sendCreds {
		h.Set("Authorization", f.headers.Authorization)
	}
	ctx = context.WithValue(ctx, origHeadersKey{}, h.Clone())
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header = h
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	return req, nil
}

// sleepBackoff waits before retry attempt n (1-based).
func (f *fetcher) sleepBackoff(ctx context.Context, attempt int) error {
	wait := f.backoff * time.Duration(1<<uint(attempt-1))
	if wait > 30*time.Second {
		wait = 30 * time.Second
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// do issues a request with retry/backoff on transient failures and returns the
// response with its body unread. Callers that read the body themselves (the
// direct downloader) handle mid-body failures; get covers everyone else.
func (f *fetcher) do(ctx context.Context, method, url, byteRange string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= f.retries; attempt++ {
		if attempt > 0 {
			if err := f.sleepBackoff(ctx, attempt); err != nil {
				return nil, err
			}
		}
		resp, retry, err := f.once(ctx, method, url, byteRange)
		if err == nil {
			return resp, nil
		}
		if !retry {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// once issues one request. It reports whether a failure is worth retrying.
func (f *fetcher) once(ctx context.Context, method, url, byteRange string) (*http.Response, bool, error) {
	if f.gate != nil {
		if err := f.gate(ctx); err != nil {
			return nil, false, err
		}
	}
	req, err := f.request(ctx, method, url, byteRange)
	if err != nil {
		return nil, false, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, false, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
	herr := &HTTPError{Status: resp.StatusCode, URL: url}
	err = herr
	if msg := strings.TrimSpace(string(body)); msg != "" && len(msg) < 200 && !looksLikeHTML(body) {
		err = fmt.Errorf("%w: %s", herr, msg)
	}
	// 4xx other than 408/429 will not get better by trying again.
	retry := resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout ||
		resp.StatusCode == http.StatusTooManyRequests
	return nil, retry, err
}

// What a get is for: media bodies are checked for HTML error pages.
const (
	bodyAny   = iota // manifests, keys, captions
	bodyMedia        // segments and init segments
)

// get downloads a whole resource into memory and returns it with the URL it
// was finally served from (after redirects), which relative references in a
// manifest must be resolved against. A connection that breaks mid-body is
// retried under the same backoff policy as a failed request.
func (f *fetcher) get(ctx context.Context, url, byteRange string, kind int) ([]byte, string, error) {
	var lastErr error
	for attempt := 0; attempt <= f.retries; attempt++ {
		if attempt > 0 {
			if err := f.sleepBackoff(ctx, attempt); err != nil {
				return nil, "", err
			}
		}
		resp, retry, err := f.once(ctx, http.MethodGet, url, byteRange)
		if err != nil {
			if !retry {
				return nil, "", err
			}
			lastErr = err
			continue
		}
		final := resp.Request.URL.String()
		cr := f.wrap(ctx, resp.Body)
		data, err := io.ReadAll(cr)
		_ = resp.Body.Close()
		if err != nil {
			f.uncount(cr.n)
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			lastErr = fmt.Errorf("reading %s: %w", shortURL(url), err)
			continue
		}
		if kind == bodyMedia && isHTMLResponse(resp, data) {
			f.uncount(cr.n)
			lastErr = fmt.Errorf("%s returned an HTML page instead of media (blocked or expired link?)", shortURL(url))
			continue
		}
		return data, final, nil
	}
	return nil, "", lastErr
}

// uncount takes back bytes counted for a body that is being thrown away.
func (f *fetcher) uncount(n int64) {
	if f.onBytes != nil && n > 0 {
		f.onBytes(-int(n))
	}
}

// bytes downloads a media resource (segment, init segment) into memory.
func (f *fetcher) bytes(ctx context.Context, url, byteRange string) ([]byte, error) {
	b, _, err := f.get(ctx, url, byteRange, bodyMedia)
	return b, err
}

// text downloads a manifest and returns it with its final URL.
func (f *fetcher) text(ctx context.Context, url string) (string, string, error) {
	b, final, err := f.get(ctx, url, "", bodyAny)
	return string(b), final, err
}

// isHTMLResponse spots an error page served with 200 in place of media.
func isHTMLResponse(resp *http.Response, body []byte) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return true
	}
	return looksLikeHTML(body)
}

func looksLikeHTML(body []byte) bool {
	head := strings.ToLower(strings.TrimSpace(string(body[:min(len(body), 256)])))
	head = strings.TrimPrefix(head, bom)
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html")
}

// wrap applies rate limiting and byte accounting to a response body.
func (f *fetcher) wrap(ctx context.Context, r io.Reader) *countingReader {
	return &countingReader{ctx: ctx, r: r, f: f}
}

type countingReader struct {
	ctx context.Context
	r   io.Reader
	f   *fetcher
	n   int64 // bytes read so far
}

func (c *countingReader) Read(p []byte) (int, error) {
	if len(p) > 128*1024 {
		p = p[:128*1024] // keep rate-limit granularity reasonable
	}
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.f.gate != nil {
		if err := c.f.gate(c.ctx); err != nil {
			return 0, err
		}
	}
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		if c.f.limiter != nil {
			if werr := c.f.limiter.wait(c.ctx, n); werr != nil {
				return n, werr
			}
		}
		if werr := global.wait(c.ctx, n); werr != nil {
			return n, werr
		}
		if c.f.onBytes != nil {
			c.f.onBytes(n)
		}
	}
	return n, err
}

// probeSize returns content length and whether the server honours Range.
func (f *fetcher) probeSize(ctx context.Context, url string) (size int64, ranges bool, err error) {
	resp, err := f.do(ctx, http.MethodHead, url, "")
	if err == nil {
		_ = resp.Body.Close()
		size = resp.ContentLength
		ranges = strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
		if size > 0 {
			return size, ranges, nil
		}
	}
	// Some CDNs reject HEAD; ask for a single byte instead.
	resp2, err2 := f.do(ctx, http.MethodGet, url, "bytes=0-0")
	if err2 != nil {
		if err == nil {
			err = err2
		}
		return 0, false, err
	}
	defer func() { _ = resp2.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp2.Body, 8))
	if cr := resp2.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			var total int64
			if _, e := fmt.Sscanf(cr[i+1:], "%d", &total); e == nil && total > 0 {
				return total, true, nil
			}
		}
	}
	return resp2.ContentLength, false, nil
}

func shortURL(u string) string {
	if len(u) <= 120 {
		return u
	}
	return u[:100] + "…" + u[len(u)-16:]
}
