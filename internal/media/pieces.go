package media

// Spread mode: a job with Spec.Pieces fetches its pieces through pool
// proxies. A piece is a byte-range part of a direct file, an HLS/DASH media
// segment or an init segment. Every try of a piece asks the chooser for a
// proxy; a failed try goes back to the chooser for a different one, and a
// byte-range part resumes where the last try stopped.
//
// Manifests, AES keys, subtitles and the direct size probe stay on the job's
// own route (Spec.Proxy, or direct). They are small, and their success next
// to the pieces' refusals is what shows a signed link is tied to the address
// that resolved it (ErrIPBound).
//
// Pool proxies are untrusted:
//   - Cookie and Authorization only go over HTTPS to the media URL's own
//     domain; over a CONNECT tunnel the proxy sees ciphertext only. Cookies
//     the job's jar collected are likewise only sent over HTTPS.
//   - Every byte-range answer must be a 206 whose Content-Range is exactly
//     the range asked for, and no part may be longer than asked.
//   - A plain-HTTP piece that starts a file must start with a known media
//     signature (an HTTPS one cannot be altered in transit and is left
//     alone, since some sites wrap segments in odd headers).
//   - A try that receives nothing for Spec.PieceTimeout is abandoned, so a
//     stalled proxy cannot hold a piece forever.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const (
	defaultPieceTimeout = 30 * time.Second
	minPieceSize        = 4 << 20
	maxPieceSize        = 16 << 20
	maxPieceWidth       = 32
	maxPieceLogs        = 20 // failed tries logged per job before going quiet
)

var errPieceStalled = errors.New("no data through the proxy for too long")

// pieceSet is a job's spread-mode state: one client per pool proxy, built on
// demand, sharing the job's headers, cookie jar, rate limit, byte counters
// and pause gate.
type pieceSet struct {
	j        *Job
	ch       ProxyChooser
	base     *fetcher
	credHost string // the media URL's host; credentials go to its domain only
	timeout  time.Duration

	next atomic.Int64 // piece ids for segments

	allDirect bool        // DirectPieces: every piece over the job's own route
	fallback  bool        // Spec.DirectFallback
	track     *pieceTrack // the piece map of the ranged download in progress

	directPieces atomic.Int64 // pieces the job's own route carried
	directBytes  atomic.Int64
	fellBack     atomic.Bool // the fallback line was logged

	mu       sync.Mutex
	clients  map[string]*http.Client
	trs      []*http.Transport
	ok       int                 // pieces that got through a pool proxy (direct ones do not count)
	tlsOK    map[string]bool     // hosts whose certificate verified in this job
	suspects map[string][]string // host -> proxies that failed its certificate first
	failures int                 // failed tries, for log throttling
}

func newPieceSet(j *Job, base *fetcher) *pieceSet {
	ps := &pieceSet{
		j: j, ch: j.spec.Pieces, base: base,
		timeout:  j.spec.PieceTimeout,
		tlsOK:    map[string]bool{},
		suspects: map[string][]string{},
		clients:  map[string]*http.Client{},
	}
	if ps.timeout <= 0 {
		ps.timeout = defaultPieceTimeout
	}
	if d, ok := ps.ch.(interface{ directOnly() bool }); ok && d.directOnly() {
		ps.allDirect = true
	}
	ps.fallback = j.spec.DirectFallback || ps.allDirect
	if u, err := url.Parse(j.spec.URL); err == nil {
		ps.credHost = u.Hostname()
		if u.Scheme == "https" {
			ps.tlsOK[strings.ToLower(u.Hostname())] = true // the job's own route got it first
		}
	}
	return ps
}

// width is how many pieces run at once.
func (ps *pieceSet) width() int { return min(max(ps.ch.Width(), 1), maxPieceWidth) }

func (ps *pieceSet) close() {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, tr := range ps.trs {
		tr.CloseIdleConnections()
	}
	ps.trs = nil
	ps.clients = map[string]*http.Client{}
}

// credsOK: Cookie and Authorization may only cross a pool proxy inside TLS,
// and only to the domain they were given for.
func (ps *pieceSet) credsOK(u *url.URL) bool {
	return u.Scheme == "https" && ps.credHost != "" && sameDomain(ps.credHost, u.Hostname())
}

func (ps *pieceSet) redirect(req *http.Request, via []*http.Request) error {
	if err := keepBrowserHeaders(req, via); err != nil {
		return err
	}
	if !ps.credsOK(req.URL) {
		req.Header.Del("Cookie")
		req.Header.Del("Authorization")
	}
	return nil
}

func (ps *pieceSet) client(proxy string) (*http.Client, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if c, ok := ps.clients[proxy]; ok {
		return c, nil
	}
	tr, err := newTransport(proxy)
	if err != nil {
		return nil, err
	}
	tr.ResponseHeaderTimeout = ps.timeout
	tr.MaxIdleConnsPerHost = 4
	tr.IdleConnTimeout = 30 * time.Second
	var jar http.CookieJar
	if ps.base.client.Jar != nil {
		jar = httpsOnlyJar{ps.base.client.Jar}
	}
	c := &http.Client{Transport: tr, Jar: jar, CheckRedirect: ps.redirect}
	ps.clients[proxy] = c
	ps.trs = append(ps.trs, tr)
	return c, nil
}

// httpsOnlyJar shares the job's cookies with pool clients, but never puts
// them on a plain-HTTP request a proxy could read.
type httpsOnlyJar struct{ http.CookieJar }

func (j httpsOnlyJar) Cookies(u *url.URL) []*http.Cookie {
	if u.Scheme != "https" {
		return nil
	}
	return j.CookieJar.Cookies(u)
}

func (j httpsOnlyJar) SetCookies(u *url.URL, cs []*http.Cookie) {
	if u.Scheme == "https" {
		j.CookieJar.SetCookies(u, cs)
	}
}

/* --- one try of one piece ------------------------------------------- */

type pieceTry struct {
	f      *fetcher
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	proxy  string
	direct bool // the job's own route (mix): trusted, and no proxy verdicts
	report func(ok bool, bytes int64, status int)
	done   bool
}

// begin picks a proxy and prepares a fetcher whose reads keep a stall timer
// alive. The timer is held while the job is paused.
func (ps *pieceSet) begin(ctx context.Context, piece, attempt int) (*pieceTry, error) {
	proxy, report, err := ps.ch.Pick(ctx, piece, attempt)
	if err != nil {
		return nil, err
	}
	direct := proxy == DirectCarrier
	c := ps.base.client
	if !direct {
		if c, err = ps.client(proxy); err != nil {
			report(false, 0, 0)
			return nil, fmt.Errorf("pool proxy %s: %w", proxyAddr(proxy), err)
		}
	}
	tctx, cancel := context.WithCancelCause(ctx)
	t := &pieceTry{ctx: tctx, cancel: cancel, proxy: proxy, direct: direct, report: report}
	t.timer = time.AfterFunc(ps.timeout, func() { cancel(errPieceStalled) })
	f := *ps.base
	f.client = c
	if !direct {
		f.creds = ps.credsOK
	}
	gate := ps.base.gate
	f.gate = func(ctx context.Context) error {
		t.timer.Stop()
		var err error
		if gate != nil {
			err = gate(ctx)
		}
		t.timer.Reset(ps.timeout)
		return err
	}
	t.f = &f
	return t, nil
}

// cause turns the cancellation a stall caused into errPieceStalled.
func (t *pieceTry) cause(err error) error {
	if err != nil && errors.Is(context.Cause(t.ctx), errPieceStalled) {
		return fmt.Errorf("%w (%v)", errPieceStalled, err)
	}
	return err
}

// A 401 or 403 through a pool proxy is ambiguous: the proxy may be blocked by
// the site, or the link itself refused (expired, or bound to the address that
// resolved it). So a refused try reports no verdict, and the piece goes to
// another proxy:
//   - another proxy gets it: the refusing proxies were blocked, and are
//     penalised then (Penalizer);
//   - a second proxy refuses it too: the link is refused. Before any piece of
//     the job got through that is ErrIPBound (the job's own route was let in
//     moments ago); after, the link expired, and the HTTPError goes up so the
//     queue resolves it again. No proxy pays for either.
func (ps *pieceSet) verdict(err error) error {
	if refusal(err) != nil {
		return errNoVerdict
	}
	return err
}

var errNoVerdict = errors.New("no verdict")

// Penalizer is optional on a ProxyChooser: it charges a proxy for a failure
// that only turned out to be its fault later (a refusal another proxy did
// not repeat).
type Penalizer interface {
	Penalize(proxyURL string, status int)
}

// refusal returns the HTTPError of a 401/403, else nil.
func refusal(err error) *HTTPError {
	var he *HTTPError
	if errors.As(err, &he) && (he.Status == http.StatusForbidden || he.Status == http.StatusUnauthorized) {
		return he
	}
	return nil
}

// refusals tracks the proxies that refused one piece.
type refusals struct {
	proxies []string
	status  int
}

// add records a refusing proxy and says whether the link itself is refused.
func (r *refusals) add(proxy string, status int) bool {
	r.status = status
	for _, p := range r.proxies {
		if p == proxy {
			return false
		}
	}
	r.proxies = append(r.proxies, proxy)
	return len(r.proxies) >= 2
}

// settle charges the refusing proxies once another proxy got the piece.
func (ps *pieceSet) settle(r *refusals) {
	pz, ok := ps.ch.(Penalizer)
	if !ok {
		return
	}
	for _, p := range r.proxies {
		pz.Penalize(p, r.status)
	}
}

// finish reports the try's outcome to the chooser, once.
func (t *pieceTry) finish(parent context.Context, err error, n int64) {
	if t.done {
		return
	}
	t.done = true
	t.timer.Stop()
	t.cancel(nil)
	switch {
	case parent.Err() != nil, errors.Is(err, errNoVerdict):
		t.report(false, n, PieceCanceled)
	case errors.Is(err, errTampered):
		t.report(false, n, PieceTampered)
	case err == nil:
		t.report(true, n, http.StatusOK)
	default:
		status := 0
		var he *HTTPError
		if errors.As(err, &he) {
			status = he.Status
		}
		t.report(false, n, status)
	}
}

// failed records a failed try: it logs (throttled) and returns an error that
// ends the piece when two proxies refused it (see verdict).
func (ps *pieceSet) failed(what string, t *pieceTry, err error, r *refusals) error {
	ps.mu.Lock()
	ps.failures++
	n := ps.failures
	ok := ps.ok
	ps.mu.Unlock()
	if t.direct {
		if refusal(err) != nil {
			return err // the job's own route was refused: the link, not a proxy (the queue re-resolves)
		}
		if n < maxPieceLogs {
			ps.j.logf("warn", "%s direct failed: %v; trying again", what, err)
		}
		return nil
	}
	if he := refusal(err); he != nil && r.add(t.proxy, he.Status) {
		if ok == 0 {
			return fmt.Errorf("%w: HTTP %d through %d pool proxies while the job's own route was let in", ErrIPBound, he.Status, len(r.proxies))
		}
		ps.j.logf("warn", "%s was refused through %d pool proxies after other pieces got through: the link itself was refused", what, len(r.proxies))
		return err
	}
	switch {
	case n < maxPieceLogs:
		ps.j.logf("warn", "%s via %s failed: %v; trying another proxy", what, proxyAddr(t.proxy), err)
	case n == maxPieceLogs:
		ps.j.logf("warn", "%s via %s failed: %v; further piece failures are not logged", what, proxyAddr(t.proxy), err)
	}
	return nil
}

func (ps *pieceSet) succeeded(t *pieceTry, n int64) {
	if t.direct {
		ps.directPieces.Add(1)
		ps.directBytes.Add(n)
		return
	}
	ps.mu.Lock()
	ps.ok++
	ps.mu.Unlock()
}

// goDirect says whether a piece the pool could not carry may go over the
// job's own route, and logs the first time it does.
func (ps *pieceSet) goDirect(ctx context.Context, why error) bool {
	if !ps.fallback || ctx.Err() != nil {
		return false
	}
	if !ps.allDirect && ps.fellBack.CompareAndSwap(false, true) {
		ps.j.logf("warn", "proxy pool: proxies failing (%v); continuing direct for the pieces they cannot carry", why)
	}
	return true
}

// directSummary is the job's closing line on what its own route carried.
func (ps *pieceSet) directSummary() {
	if n := ps.directPieces.Load(); n > 0 && !ps.allDirect {
		ps.j.logf("info", "direct connection carried %d pieces (%s); pool proxies carried %d", n, humanSize(ps.directBytes.Load()), ps.proxyPieces())
	}
}

func (ps *pieceSet) proxyPieces() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.ok
}

// rangeDirect finishes [start+done, end] of a part over the job's own route
// with its usual retries (copyRange in direct.go). end < 0: the whole file,
// from the start.
func (ps *pieceSet) rangeDirect(ctx context.Context, piece int, rawURL string, start, done, end int64, w io.WriterAt, reset func() error) (int64, error) {
	tk := ps.track
	tk.begin(piece, core.CarrierDirect)
	if end < 0 {
		if done > 0 {
			ps.base.uncount(done)
			tk.discard(piece, done)
			if err := reset(); err != nil {
				return 0, err
			}
		}
		n, err := copyRange(ctx, ps.base, rawURL, 0, -1, w, false, func() error {
			tk.restart("") // nothing was credited yet: a stream is credited when it completes
			return reset()
		})
		if err == nil {
			ps.directPieces.Add(1)
			ps.directBytes.Add(n)
			tk.kept(piece, core.CarrierDirect, n)
			tk.finish(piece, core.CarrierDirect)
		} else {
			tk.fail(piece)
		}
		return n, err
	}
	n, err := copyRange(ctx, ps.base, rawURL, start+done, end, w, true, nil)
	tk.kept(piece, core.CarrierDirect, n)
	if err == nil && start+done+n != end+1 {
		err = fmt.Errorf("range %d-%d came back short (%d bytes)", start+done, end, n)
	}
	if err == nil {
		ps.directPieces.Add(1)
		ps.directBytes.Add(n)
		tk.finish(piece, core.CarrierDirect)
	} else {
		tk.fail(piece)
	}
	return done + n, err
}

// segmentDirect fetches a segment over the job's own route, with its usual
// retries, as a download without the pool would.
func (ps *pieceSet) segmentDirect(ctx context.Context, seg hlsSegment, decrypt func([]byte) ([]byte, error)) ([]byte, error) {
	seg.pt.begin(seg.pi, core.CarrierDirect)
	data, err := ps.base.bytes(ctx, seg.URL, seg.ByteRange)
	if err != nil {
		seg.pt.fail(seg.pi)
		return nil, err
	}
	n := int64(len(data))
	if data, err = decrypt(data); err != nil {
		seg.pt.fail(seg.pi)
		return nil, err
	}
	ps.directPieces.Add(1)
	ps.directBytes.Add(n)
	seg.pt.add(seg.pi, n)
	seg.pt.kept(seg.pi, core.CarrierDirect, n)
	seg.pt.finish(seg.pi, core.CarrierDirect)
	return data, nil
}

// Per-piece retry budget. A piece keeps going to other proxies while the
// chooser can supply them (it tops up from the pool, and only gives up when
// nothing can be leased within the lease timeout), up to maxPieceTries
// counted tries. A try through a proxy that intercepts TLS or could not even
// be reached costs nothing (the chooser drops such proxies), up to
// maxPieceTotal tries in all. A retry that lands on the same proxy again
// (there was no other) waits with backoff and is held to the job's retry
// limit.
const (
	maxPieceTries = 30
	maxPieceTotal = 100
)

var errSameProxy = errors.New("no other proxy to retry through")

type budget struct {
	counted, total, same, sameMax int
	last                          string
}

func (ps *pieceSet) newBudget() *budget { return &budget{sameMax: retryCount(ps.j.spec.RetryLimit)} }

func (b *budget) more() bool { return b.counted < maxPieceTries && b.total < maxPieceTotal }

// wait backs off before a retry on the proxy the last try used.
func (b *budget) wait(ctx context.Context, ps *pieceSet, t *pieceTry) error {
	if b.total == 0 || t.proxy != b.last {
		b.same = 0
		return nil
	}
	b.same++
	if b.same > b.sameMax {
		return errSameProxy
	}
	return ps.base.sleepBackoff(ctx, b.same)
}

// spend books a finished try.
func (b *budget) spend(t *pieceTry, err error) {
	b.total++
	b.last = t.proxy
	if !freeTry(err) {
		b.counted++
	}
}

// freeTry: the proxy, not the piece, failed outright.
func freeTry(err error) bool {
	if isTampered(err) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"is not reachable", "proxyconnect", "proxy could not reach"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// isTampered reports a certificate that failed to verify.
func isTampered(err error) bool {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ci x509.CertificateInvalidError
	return errors.As(err, &cv) || errors.As(err, &ua) || errors.As(err, &he) || errors.As(err, &ci)
}

// tamper decides what a certificate failure through a proxy means. When the
// host has verified in this job (the job's own route fetched it, or a pool
// proxy got a piece from it over TLS), the proxy is intercepting: it is
// reported PieceTampered and banned. Otherwise it may be the site's own
// certificate, so it carries no verdict yet; if the host later verifies,
// the proxy is banned then (Penalizer).
func (ps *pieceSet) tamper(t *pieceTry, rawURL string) error {
	host := hostOf(rawURL)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.tlsOK[host] {
		return errTampered
	}
	if !slices.Contains(ps.suspects[host], t.proxy) {
		ps.suspects[host] = append(ps.suspects[host], t.proxy)
	}
	return errNoVerdict
}

var errTampered = errors.New("TLS interception")

// verified notes a host whose certificate checked out through a proxy, and
// bans the proxies that had failed it.
func (ps *pieceSet) verified(rawURL string) {
	if !strings.HasPrefix(strings.ToLower(rawURL), "https:") {
		return
	}
	host := hostOf(rawURL)
	ps.mu.Lock()
	ps.tlsOK[host] = true
	sus := ps.suspects[host]
	delete(ps.suspects, host)
	ps.mu.Unlock()
	if pz, ok := ps.ch.(Penalizer); ok {
		for _, p := range sus {
			pz.Penalize(p, PieceTampered)
		}
	}
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

/* --- byte ranges (direct) ------------------------------------------- */

// copyRange fetches [start, end] of rawURL into w through pool proxies,
// resuming on another proxy from where a failed try stopped. total is the
// file size every Content-Range must report. With end < 0 the server does
// not do ranges: the whole file is one piece and each try starts over (via
// reset).
func (ps *pieceSet) copyRange(ctx context.Context, piece int, rawURL string, start, end, total int64, w io.WriterAt, reset func() error) (int64, error) {
	var done int64
	var lastErr error
	what := fmt.Sprintf("part %d", piece+1)
	tk := ps.track
	w = tk.writer(w, piece)
	if ps.allDirect {
		return ps.rangeDirect(ctx, piece, rawURL, start, 0, end, w, reset)
	}
	var refused refusals
	b := ps.newBudget()
	for attempt := 0; b.more(); attempt++ {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		t, err := ps.begin(ctx, piece, attempt)
		if err != nil {
			if ps.goDirect(ctx, err) {
				return ps.rangeDirect(ctx, piece, rawURL, start, done, end, w, reset)
			}
			return done, joinTry(lastErr, err)
		}
		if err := b.wait(ctx, ps, t); err != nil {
			t.finish(ctx, errNoVerdict, 0)
			if errors.Is(err, errSameProxy) && lastErr != nil {
				if ps.goDirect(ctx, lastErr) {
					return ps.rangeDirect(ctx, piece, rawURL, start, done, end, w, reset)
				}
				return done, lastErr
			}
			return done, err
		}
		if end < 0 && done > 0 {
			ps.base.uncount(done)
			tk.discard(piece, done)
			if err := reset(); err != nil {
				t.finish(ctx, err, 0)
				return 0, err
			}
			done = 0
		}
		carrier := carrierOf(t.proxy)
		tk.begin(piece, carrier)
		n, err := ps.fetchRange(t, rawURL, start+done, end, total, w)
		done += n
		err = t.cause(err)
		t.finish(ctx, ps.judge(t, rawURL, err), n)
		if err == nil || end >= 0 {
			tk.kept(piece, carrier, n) // a part keeps what a failed try wrote: the next resumes after it
		}
		if err == nil {
			tk.finish(piece, carrier)
		} else {
			tk.fail(piece)
		}
		if err == nil {
			ps.succeeded(t, n)
			ps.verified(rawURL)
			ps.settle(&refused)
			return done, nil
		}
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		b.spend(t, err)
		if stop := ps.failed(what, t, err, &refused); stop != nil {
			return done, stop
		}
		lastErr = err
	}
	if ps.goDirect(ctx, fmt.Errorf("%s gave up after %d tries", what, b.total)) {
		return ps.rangeDirect(ctx, piece, rawURL, start, done, end, w, reset)
	}
	return done, fmt.Errorf("gave up after %d tries through pool proxies: %w", b.total, lastErr)
}

// fetchRange is one try: [at, end] (or the whole file when end < 0).
func (ps *pieceSet) fetchRange(t *pieceTry, rawURL string, at, end, total int64, w io.WriterAt) (int64, error) {
	byteRange := ""
	if end >= 0 {
		byteRange = fmt.Sprintf("bytes=%d-%d", at, end)
	}
	resp, _, err := t.f.once(t.ctx, http.MethodGet, rawURL, byteRange)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	want := int64(-1)
	if end >= 0 {
		if resp.StatusCode != http.StatusPartialContent {
			return 0, fmt.Errorf("asked for %s, got HTTP %d", byteRange, resp.StatusCode)
		}
		s, e, tot, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || s != at || e != end || (total > 0 && tot != total) {
			return 0, fmt.Errorf("asked for %s/%d, got Content-Range %q", byteRange, total, resp.Header.Get("Content-Range"))
		}
		want = end - at + 1
	}
	body := io.Reader(resp.Body)
	if at == 0 {
		br := bufio.NewReaderSize(resp.Body, 512)
		head, _ := br.Peek(512)
		if isHTMLContentType(resp) || looksLikeHTML(head) {
			return 0, fmt.Errorf("%s returned an HTML page instead of media", shortURL(rawURL))
		}
		if !t.direct && strings.EqualFold(resp.Request.URL.Scheme, "http") && !looksLikeMedia(head) {
			return 0, errors.New("plain-HTTP answer through the proxy does not start like a media file")
		}
		body = br
	}
	if want >= 0 {
		body = io.LimitReader(body, want)
	}
	n, err := io.Copy(&offsetWriter{w: w, off: at}, t.f.wrap(t.ctx, body))
	if err == nil && want >= 0 && n != want {
		err = fmt.Errorf("range came back short (%d of %d bytes)", n, want)
	}
	return n, err
}

// parseContentRange reads "bytes start-end/total" (total may be "*": -1).
func parseContentRange(v string) (start, end, total int64, ok bool) {
	v = strings.TrimSpace(v)
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	a, b, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err1, err2 error
	start, err1 = strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	end, err2 = strconv.ParseInt(strings.TrimSpace(b), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, 0, false
	}
	total = -1
	if tot = strings.TrimSpace(tot); tot != "*" {
		t, err := strconv.ParseInt(tot, 10, 64)
		if err != nil {
			return 0, 0, 0, false
		}
		total = t
	}
	return start, end, total, true
}

// pieceSize picks the part size for a spread direct download: about two
// parts per slot, kept between 4 and 16 MiB.
func (ps *pieceSet) pieceSize(size int64) int64 {
	if s := ps.j.spec.PieceSize; s > 0 {
		return s
	}
	return min(max(size/int64(2*ps.width()), minPieceSize), maxPieceSize)
}

// downloadSpread fetches a direct file as byte-range parts spread over pool
// proxies, at most width() at once, each into its place in dest. Finished
// parts are recorded in the work folder, so a later Run of the same job
// resumes with the rest (resume.go).
func downloadSpread(j *Job, ps *pieceSet, rawURL, dest string, size int64) (err error) {
	dir := filepath.Dir(dest)
	st := loadParts(dir, urlPath(rawURL), size, dest)
	var file *os.File
	if st != nil {
		file, err = os.OpenFile(dest, os.O_RDWR, 0)
	} else {
		st = &partsState{Path: urlPath(rawURL), Size: size, PartSize: ps.pieceSize(size)}
		st.Done = make([]bool, st.parts())
		file, err = os.Create(dest)
		if err == nil {
			err = file.Truncate(size)
		}
		if err == nil {
			err = st.save(dir)
		}
	}
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	partSize, parts := st.PartSize, st.parts()
	tk := j.pm.addTrack("file", "bytes", parts)
	for i := range parts {
		from := int64(i) * partSize
		to := min(from+partSize, size) - 1
		tk.span(i, float64(from), float64(to), to-from+1)
		if st.Done[i] {
			tk.resumed(i, to-from+1)
		}
	}
	ps.track = tk
	have, haveParts := st.doneBytes()
	if haveParts > 0 {
		j.addBytes(int(have))
		j.logf("info", "resuming: %d of %d parts (%s) are already downloaded", haveParts, parts, humanSize(have))
	}
	width := min(ps.width(), parts-haveParts)
	over := "pool proxies"
	if ps.allDirect {
		over = "the direct connection"
	}
	j.logf("info", "spreading %s over %s: %d parts of %s, %d at a time", humanSize(size), over, parts, humanSize(partSize), width)

	var smu sync.Mutex
	finished := func(i int) error {
		smu.Lock()
		defer smu.Unlock()
		if err := file.Sync(); err != nil { // the data before the record of it
			return err
		}
		st.Done[i] = true
		return st.save(dir)
	}

	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	idx := make(chan int)
	errCh := make(chan error, parts)
	var wg sync.WaitGroup
	for range max(width, 1) {
		wg.Go(func() {
			for i := range idx {
				start := int64(i) * partSize
				end := min(start+partSize, size) - 1
				_, err := ps.copyRange(ctx, i, rawURL, start, end, size, file, nil)
				if err == nil {
					err = finished(i)
				}
				if err != nil {
					errCh <- fmt.Errorf("part %d/%d: %w", i+1, parts, err)
					cancel()
				}
			}
		})
	}
feed:
	for i := range parts {
		if st.Done[i] {
			continue
		}
		select {
		case idx <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(idx)
	wg.Wait()
	close(errCh)
	if j.canceled() {
		return ErrCanceled
	}
	if err := firstRealError(errCh); err != nil {
		return err
	}
	return file.Sync()
}

// downloadSpreadStream is a spread direct download from a server without
// Range support: one proxy at a time carries the whole file, and a failed
// try starts over through another.
func downloadSpreadStream(j *Job, ps *pieceSet, rawURL, dest string) (err error) {
	j.logf("info", "the server does not do range requests; downloading through one pool proxy at a time")
	file, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	reset := func() error {
		if err := file.Truncate(0); err != nil {
			return err
		}
		_, err := file.Seek(0, io.SeekStart)
		return err
	}
	ps.track = j.pm.addTrack("file", "bytes", 1)
	if _, err := ps.copyRange(j.ctx, 0, rawURL, 0, -1, -1, file, reset); err != nil {
		if j.canceled() {
			return ErrCanceled
		}
		return err
	}
	return file.Sync()
}

// firstRealError returns the first error that is not a sibling's cancel.
func firstRealError(errCh <-chan error) error {
	var first error
	for err := range errCh {
		if !errors.Is(err, context.Canceled) {
			return err
		}
		if first == nil {
			first = err
		}
	}
	return first
}

/* --- segments (HLS, DASH) ------------------------------------------- */

// segment fetches one segment through pool proxies. check turns the raw body
// into the bytes to keep (decrypting it) or rejects it; a rejection counts
// against the proxy and the segment is fetched again through another.
func (ps *pieceSet) segment(ctx context.Context, seg hlsSegment, decrypt func([]byte) ([]byte, error)) ([]byte, error) {
	piece := int(ps.next.Add(1))
	if ps.allDirect {
		return ps.segmentDirect(ctx, seg, decrypt)
	}
	check := segmentCheck(seg.URL, decrypt)
	var lastErr error
	var refused refusals
	b := ps.newBudget()
	for attempt := 0; b.more(); attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t, err := ps.begin(ctx, piece, attempt)
		if err != nil {
			if ps.goDirect(ctx, err) {
				return ps.segmentDirect(ctx, seg, decrypt)
			}
			return nil, joinTry(lastErr, err)
		}
		if err := b.wait(ctx, ps, t); err != nil {
			t.finish(ctx, errNoVerdict, 0)
			if errors.Is(err, errSameProxy) && lastErr != nil {
				if ps.goDirect(ctx, lastErr) {
					return ps.segmentDirect(ctx, seg, decrypt)
				}
				return nil, lastErr
			}
			return nil, err
		}
		carrier := carrierOf(t.proxy)
		seg.pt.begin(seg.pi, carrier)
		data, n, err := ps.fetchSegment(t, seg)
		if err == nil {
			if t.direct {
				data, err = decrypt(data) // the job's own route: no proxy could have altered it
			} else {
				data, err = check(data)
			}
		}
		err = t.cause(err)
		t.finish(ctx, ps.judge(t, seg.URL, err), n)
		if err == nil {
			seg.pt.add(seg.pi, n)
			seg.pt.kept(seg.pi, carrier, n)
			seg.pt.finish(seg.pi, carrier)
		} else {
			seg.pt.fail(seg.pi)
		}
		if err == nil {
			ps.succeeded(t, n)
			ps.verified(seg.URL)
			ps.settle(&refused)
			return data, nil
		}
		if n > 0 {
			ps.base.uncount(n)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrDRM) {
			return nil, err
		}
		b.spend(t, err)
		if stop := ps.failed("segment "+shortURL(urlPath(seg.URL)), t, err, &refused); stop != nil {
			return nil, stop
		}
		lastErr = err
	}
	if ps.goDirect(ctx, fmt.Errorf("segment %s gave up after %d tries", shortURL(urlPath(seg.URL)), b.total)) {
		return ps.segmentDirect(ctx, seg, decrypt)
	}
	return nil, fmt.Errorf("gave up after %d tries through pool proxies: %w", b.total, lastErr)
}

// judge is what a finished try reports: refusals and unverified certificate
// failures carry no verdict yet, interception is reported as tampering.
func (ps *pieceSet) judge(t *pieceTry, rawURL string, err error) error {
	if t.direct {
		return err // no proxy to judge
	}
	if err != nil && isTampered(err) {
		return ps.tamper(t, rawURL)
	}
	return ps.verdict(err)
}

func (ps *pieceSet) fetchSegment(t *pieceTry, seg hlsSegment) ([]byte, int64, error) {
	resp, _, err := t.f.once(t.ctx, http.MethodGet, seg.URL, seg.ByteRange)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.Reader(resp.Body)
	want := int64(-1)
	if seg.ByteRange != "" {
		s, e, ok := parseRangeHeader(seg.ByteRange)
		cs, ce, _, cok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || resp.StatusCode != http.StatusPartialContent || !cok || cs != s || ce != e {
			return nil, 0, fmt.Errorf("asked for %s, got HTTP %d %q", seg.ByteRange, resp.StatusCode, resp.Header.Get("Content-Range"))
		}
		want = e - s + 1
		body = io.LimitReader(body, want)
	}
	cr := t.f.wrap(t.ctx, body)
	data, err := io.ReadAll(cr)
	if err != nil {
		return nil, cr.n, err
	}
	if want >= 0 && int64(len(data)) != want {
		return nil, cr.n, fmt.Errorf("segment came back short (%d of %d bytes)", len(data), want)
	}
	if isHTMLResponse(resp, data) {
		return nil, cr.n, errors.New("got an HTML page instead of a segment")
	}
	return data, cr.n, nil
}

// segmentCheck is the content check for a segment fetched through a pool
// proxy: decrypt, then, for plain HTTP, insist on a media signature.
func segmentCheck(rawURL string, decrypt func([]byte) ([]byte, error)) func([]byte) ([]byte, error) {
	plain := strings.HasPrefix(strings.ToLower(rawURL), "http:")
	return func(b []byte) ([]byte, error) {
		out, err := decrypt(b)
		if err != nil {
			return nil, err
		}
		if plain && len(out) > 0 && !looksLikeMedia(out) {
			return nil, errors.New("plain-HTTP segment through the proxy does not look like media")
		}
		return out, nil
	}
}

// parseRangeHeader reads "bytes=start-end".
func parseRangeHeader(v string) (start, end int64, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes=")
	if !found {
		return 0, 0, false
	}
	a, b, found := strings.Cut(rest, "-")
	if !found {
		return 0, 0, false
	}
	s, err1 := strconv.ParseInt(a, 10, 64)
	e, err2 := strconv.ParseInt(b, 10, 64)
	return s, e, err1 == nil && err2 == nil && e >= s
}

/* --- helpers -------------------------------------------------------- */

// looksLikeMedia recognises the containers segments and files come in.
func looksLikeMedia(b []byte) bool {
	switch {
	case len(b) >= 8 && mp4Box[string(b[4:8])]:
		return true
	case len(b) >= 1 && b[0] == 0x47 && (len(b) < 189 || b[188] == 0x47): // MPEG-TS
		return true
	case len(b) >= 4 && bytes.Equal(b[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}): // EBML (mkv, webm)
		return true
	case len(b) >= 3 && (string(b[:3]) == "FLV" || string(b[:3]) == "ID3"):
		return true
	case len(b) >= 4 && (string(b[:4]) == "OggS" || string(b[:4]) == "RIFF" || string(b[:4]) == "fLaC"):
		return true
	case len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0: // ADTS AAC, MPEG audio
		return true
	}
	return false
}

var mp4Box = map[string]bool{
	"ftyp": true, "styp": true, "moov": true, "moof": true, "mdat": true, "sidx": true,
	"free": true, "skip": true, "wide": true, "emsg": true, "prft": true, "uuid": true,
}

// proxyAddr is a proxy's host:port, never its credentials.
func proxyAddr(proxy string) string {
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" {
		return "?"
	}
	return u.Host
}

func urlPath(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		return u.Path
	}
	return raw
}

func joinTry(last, err error) error {
	if last == nil {
		return err
	}
	return fmt.Errorf("%w (then: %v)", last, err)
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
