package extract

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// The Referer gate: the <source> URL only leads to media with Referer =
// the page; otherwise it redirects to a decoy that 403s. Thumbnails named
// like videos must never win.
func TestLuxGateResolvesRealMedia(t *testing.T) {
	s := testsite.New(t)
	page := s.Page(testsite.PathLux)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: page})

	if res.Kind != core.KindDirect || !strings.HasPrefix(res.URL, s.URL()+testsite.PathMedia+"?md5=") {
		dumpCands(t, res)
		t.Fatalf("resolved %s %s, want direct %s?md5=...", res.Kind, res.URL, testsite.PathMedia)
	}
	if res.Headers.Referer != page {
		t.Errorf("Headers.Referer = %q, want page URL", res.Headers.Referer)
	}
	if res.Headers.UserAgent != DefaultUserAgent {
		t.Errorf("Headers.UserAgent = %q", res.Headers.UserAgent)
	}
	if res.Resolver != StageHTML || res.Title != testsite.LuxTitle || res.Ext != "mp4" {
		t.Errorf("resolver=%q title=%q ext=%q", res.Resolver, res.Title, res.Ext)
	}
	if want := fileSize(t, s, "full.mp4"); res.Size != want {
		t.Errorf("Size = %d, want %d", res.Size, want)
	}
	src := oneCand(t, res, "/cf-stream/12345/")
	if !src.Accepted || src.Source != "html:source" || src.FinalURL != res.URL {
		t.Errorf("cf-stream candidate: %+v", src)
	}
	thumbs := cands(res, "/cf-thumbs/")
	if len(thumbs) == 0 {
		t.Error("thumbnail fragments should be listed as rejected candidates")
	}
	for _, c := range thumbs {
		if c.Accepted || !strings.Contains(c.Reason, "media extension") {
			t.Errorf("thumbnail %s: accepted=%v reason=%q", c.URL, c.Accepted, c.Reason)
		}
	}
	for _, r := range s.Requests() {
		if strings.HasPrefix(r.Path, testsite.PathDecoyPrefix) || strings.HasPrefix(r.Path, "/cf-thumbs/") {
			t.Errorf("should not have requested %s", r.Path)
		}
	}
}

// Without the right Referer the same URL lands on the decoy; the reason has
// to say so, and the page still resolves.
func TestDecoyRedirectIsExplained(t *testing.T) {
	s := testsite.New(t)
	page := s.Page(testsite.PathLux)
	first := resolve(t, newX(t, Options{}), core.Request{PageURL: page})
	stream := oneCand(t, first, "/cf-stream/12345/").URL

	res := resolve(t, newX(t, Options{}), core.Request{PageURL: page, Media: []core.MediaHint{
		{URL: stream, Headers: &core.Headers{Referer: "https://elsewhere.example/"}},
	}})
	hint := oneCand(t, res, "md5="+mustQuery(t, stream, "md5"))
	if hint.Accepted || !strings.Contains(hint.Reason, "403") || !strings.Contains(hint.Reason, "decoy") ||
		!strings.Contains(hint.Reason, "/cf-stream/api/v1/media/") {
		t.Errorf("hint reason = %q", hint.Reason)
	}
	if res.Resolver != StageHTML || !strings.HasPrefix(res.URL, s.URL()+testsite.PathMedia) {
		t.Errorf("resolved via %s to %s", res.Resolver, res.URL)
	}
}

func mustQuery(t *testing.T, raw, key string) string {
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get(key)
}

// Signed URLs expire; Resolve re-fetches the page each time, so a fresh
// call after expiry yields a fresh token, and a stale hint is rejected.
func TestExpiredTokenRefresh(t *testing.T) {
	s := testsite.New(t)
	page := s.Page(testsite.PathLux)
	x := newX(t, Options{})
	first := resolve(t, x, core.Request{PageURL: page})
	oldStream := oneCand(t, first, "/cf-stream/").URL

	s.Expire()
	// Both the page's signed URL and the resolved media URL are dead now,
	// so a downloader holding the old Resolved must re-resolve.
	for _, u := range []string{oldStream, first.URL} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("Referer", page)
		req.Header.Set("User-Agent", DefaultUserAgent)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expired %s answered %d", u, resp.StatusCode)
		}
	}

	second := resolve(t, x, core.Request{PageURL: page, Media: []core.MediaHint{{URL: oldStream}}})
	if second.URL == first.URL || mustQuery(t, second.URL, "md5") == mustQuery(t, first.URL, "md5") {
		t.Errorf("second resolve reused the token: %s", second.URL)
	}
	if stale := oneCand(t, second, mustQuery(t, oldStream, "md5")); stale.Accepted || !strings.Contains(stale.Reason, "HTTP 403") {
		t.Errorf("stale hint: %+v", stale)
	}
	if s.Hits(testsite.PathLux) != 2 {
		t.Errorf("page fetched %d times, want 2", s.Hits(testsite.PathLux))
	}
}

// Validation is a 4 KB ranged read, not a download.
func TestValidationReadsLittle(t *testing.T) {
	s := testsite.New(t)
	x := newX(t, Options{})
	resolve(t, x, core.Request{PageURL: s.Page(testsite.PathLux)})
	resolve(t, x, core.Request{PageURL: s.Page(testsite.PathKTPage)})
	for _, p := range []string{testsite.PathMedia, testsite.PathSmall} {
		if n := s.BytesServed(p); n == 0 || n > 8<<10 {
			t.Errorf("%s: served %d bytes during validation", p, n)
		}
	}
}

// A good hint ends the pipeline before the page is even fetched.
func TestHintEarlyStop(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{
		PageURL: s.Page(testsite.PathLux),
		Title:   "Client title",
		Media:   []core.MediaHint{{URL: s.Page(testsite.PathMedia), Kind: "direct"}},
	})
	if res.Resolver != StageHint || res.URL != s.Page(testsite.PathMedia) || res.Title != "Client title" {
		t.Errorf("got %s %s %q", res.Resolver, res.URL, res.Title)
	}
	if n := s.Hits(testsite.PathLux); n != 0 {
		t.Errorf("page fetched %d times after a good hint", n)
	}
}

// The page URL itself can be the media.
func TestPageURLIsMedia(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathMedia)})
	if res.Resolver != StagePage || res.URL != s.Page(testsite.PathMedia) {
		t.Errorf("got %s %s", res.Resolver, res.URL)
	}
	// No extension: the page fetch sees video/mp4, stops reading, and the
	// page URL becomes the candidate.
	res = resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathNoExt)})
	if res.Resolver != StagePage || res.URL != s.Page(testsite.PathNoExt) || res.Ext != "mp4" {
		dumpCands(t, res)
		t.Errorf("no-ext page: got %s %s %s", res.Resolver, res.URL, res.Ext)
	}
	if c := oneCand(t, res, testsite.PathNoExt); c.Source != "page:content-type" {
		t.Errorf("source %s", c.Source)
	}
}

func TestRejections(t *testing.T) {
	s := testsite.New(t)
	thumb := s.Page("/cf-thumbs/5/f/3/a/9/a.mp4/a.mp4-9b.jpg")
	res, err := newX(t, Options{}).Resolve(context.Background(), core.Request{
		PageURL: s.Page(testsite.PathHTMLMedia),
		Media: []core.MediaHint{
			{URL: s.Page(testsite.PathTiny)},
			{URL: s.Page(testsite.PathPreview)},
			{URL: thumb},
			{URL: "https://securepubads.g.doubleclick.net/x/video.mp4"},
			{URL: "blob:" + s.URL() + "/1234"},
			{URL: s.Page("/missing.mp4")},
		},
	})
	if !errors.Is(err, ErrNoMedia) {
		dumpCands(t, res)
		t.Fatalf("err = %v, want ErrNoMedia", err)
	}
	for sub, want := range map[string]string{
		testsite.PathHTMLMedia: "text/html",
		testsite.PathTiny:      "too small",
		testsite.PathPreview:   "preview",
		"a.mp4-9b.jpg":         "image/jpeg is not media",
		"doubleclick":          "ad/tracker",
		"blob:":                "unsupported scheme",
		"/missing.mp4":         "HTTP 404",
	} {
		c := oneCand(t, res, sub)
		if c.Accepted || !strings.Contains(c.Reason, want) {
			t.Errorf("%s: accepted=%v reason=%q, want %q", sub, c.Accepted, c.Reason, want)
		}
	}
	if n := s.Hits(testsite.PathPreview); n != 0 {
		t.Errorf("preview was requested %d times; URL filters need no network", n)
	}
}

// The ad pre-roll master is listed first on the page and must lose; the
// real master's best variant and its audio rendition are selected.
func TestHLSAdPrerollLoses(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathHLSPage)})
	if res.Kind != core.KindHLS || res.URL != s.Page(testsite.PathHLSMaster) {
		dumpCands(t, res)
		t.Fatalf("resolved %s %s", res.Kind, res.URL)
	}
	if res.VideoURL != s.Page("/hls/v720/index.m3u8") || res.AudioURL != s.Page("/hls/aud/index.m3u8") {
		t.Errorf("tracks video=%s audio=%s", res.VideoURL, res.AudioURL)
	}
	if res.Height != 720 || res.Width != 1280 || res.Ext != "mp4" || res.Duration < 2.5 || res.Duration > 3.5 {
		t.Errorf("%dx%d ext=%s dur=%.2f", res.Width, res.Height, res.Ext, res.Duration)
	}
	if ad := oneCand(t, res, testsite.PathAdMaster); ad.Accepted || !strings.Contains(ad.Reason, "ad/") {
		t.Errorf("ad: %+v", ad)
	}
}

func TestMaxHeightHLS(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{Quality: core.Quality{MaxHeight: 480}}), core.Request{PageURL: s.Page(testsite.PathHLSPage)})
	if res.VideoURL != s.Page("/hls/v360/index.m3u8") || res.Height != 360 {
		t.Errorf("MaxHeight 480 picked %s (%dp)", res.VideoURL, res.Height)
	}
	// The request's own quality wins over the extractor default.
	res = resolve(t, newX(t, Options{Quality: core.Quality{MaxHeight: 480}}), core.Request{
		PageURL: s.Page(testsite.PathHLSPage), Quality: core.Quality{MaxHeight: 1080},
	})
	if res.Height != 720 {
		t.Errorf("request MaxHeight 1080 picked %dp", res.Height)
	}
}

// kt_player flashvars carry function/0/ URLs ending in ".mp4/".
func TestKTPlayerFlashvars(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathKTPage)})
	if res.URL != s.Page(testsite.PathMedia) {
		dumpCands(t, res)
		t.Fatalf("resolved %s", res.URL)
	}
	c := oneCand(t, res, "/12345.mp4/")
	if c.Source != "html:script" || strings.Contains(c.URL, "function/0") || !c.Accepted {
		t.Errorf("flashvars candidate %+v", c)
	}
}

func TestMaxHeightDirectWithProbe(t *testing.T) {
	s := testsite.New(t)
	if _, err := lookPath("ffprobe"); err != nil {
		t.Skip("no ffprobe")
	}
	hooks := Hooks{Probe: ffprobeHook}
	res := resolve(t, newX(t, Options{Hooks: hooks}), core.Request{PageURL: s.Page(testsite.PathKTPage)})
	if res.Height != 360 || res.Duration < 2.5 {
		t.Errorf("uncapped: %dp %.1fs %s", res.Height, res.Duration, res.URL)
	}
	res = resolve(t, newX(t, Options{Hooks: hooks}), core.Request{PageURL: s.Page(testsite.PathKTPage), Quality: core.Quality{MaxHeight: 240}})
	if res.Height != 180 || res.URL != s.Page(testsite.PathSmall) {
		dumpCands(t, res)
		t.Errorf("MaxHeight 240: %dp %s", res.Height, res.URL)
	}
}

func TestJSONInScript(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathJSONPage)})
	if res.Kind != core.KindHLS || res.URL != s.Page(testsite.PathHLSMaster) {
		dumpCands(t, res)
		t.Fatalf("resolved %s %s", res.Kind, res.URL)
	}
	if c := oneCand(t, res, testsite.PathHLSMaster); c.Source != "html:script" {
		t.Errorf("source %s", c.Source)
	}
}

// The iframe is fetched with Referer = the parent page (the player 403s
// otherwise), and its media is validated with Referer = the iframe.
func TestIframeEmbed(t *testing.T) {
	s := testsite.New(t)
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page(testsite.PathEmbedPage)})
	if res.URL != s.CDNURL()+testsite.PathMedia || res.Headers.Referer != s.CDNURL()+testsite.PathPlayer {
		dumpCands(t, res)
		t.Fatalf("resolved %s with Referer %s", res.URL, res.Headers.Referer)
	}
	if c := oneCand(t, res, testsite.PathMedia); c.Source != "html:iframe:video" {
		t.Errorf("source %s", c.Source)
	}
}

func TestDRM(t *testing.T) {
	s := testsite.New(t)
	res, err := newX(t, Options{}).Resolve(context.Background(), core.Request{PageURL: s.Page(testsite.PathDRMPage)})
	if !errors.Is(err, ErrDRM) {
		t.Fatalf("err = %v, want ErrDRM", err)
	}
	if res == nil || res.Title != "DRM page" {
		t.Fatalf("want candidates and title on error, got %+v", res)
	}
	if c := oneCand(t, res, testsite.PathDRM); c.Accepted || !strings.Contains(c.Reason, "DRM") {
		t.Errorf("drm candidate %+v", c)
	}
}

// Client cookies belong to the page's site: they go to the page and to
// same-site hops, never to the cross-site CDN the stream redirects to.
func TestCookiesStaySameSite(t *testing.T) {
	s := testsite.New(t)
	cookie := testsite.CookieName + "=" + testsite.CookieValue
	res := resolve(t, newX(t, Options{}), core.Request{
		PageURL: s.Page(testsite.PathCookiePage),
		Headers: core.Headers{Cookie: cookie, UserAgent: "ClientUA/1.0"},
	})
	if res.URL != s.CDNURL()+testsite.PathMedia {
		dumpCands(t, res)
		t.Fatalf("resolved %s", res.URL)
	}
	if res.Headers.Cookie != "" || res.Headers.UserAgent != "ClientUA/1.0" || res.Headers.Origin != s.URL() {
		t.Errorf("headers %+v", res.Headers)
	}
	for _, r := range s.Requests() {
		got := r.Header.Get("Cookie")
		switch {
		case r.Server == "cdn" && got != "":
			t.Errorf("cookie %q leaked to cdn %s", got, r.Path)
		case r.Server == "site" && got != cookie:
			t.Errorf("site %s got cookie %q", r.Path, got)
		case r.Server == "cdn" && r.Header.Get("Origin") != s.URL():
			t.Errorf("cross-site hop %s without Origin", r.Path)
		case r.Header.Get("User-Agent") != "ClientUA/1.0":
			t.Errorf("%s %s: UA %q", r.Server, r.Path, r.Header.Get("User-Agent"))
		}
	}
}

type testResolver struct{}

func (testResolver) Name() string { return "test" }
func (testResolver) Match(u *url.URL) bool {
	return u.Hostname() == "127.0.0.1" && strings.HasPrefix(u.Path, "/site-resolver-test/")
}

func (testResolver) Resolve(ctx context.Context, env *Env, req core.Request) ([]Found, error) {
	body, status, err := env.Fetch(ctx, strings.Replace(req.PageURL, "/site-resolver-test/", "/videos/", 1), "")
	if err != nil || status != 200 || !strings.Contains(string(body), "thisPlayer") {
		return nil, errors.New("api failed")
	}
	u, _ := url.Parse(req.PageURL)
	return []Found{{URL: u.Scheme + "://" + u.Host + testsite.PathMedia, Source: "api", Structural: true, Title: "From API"}}, nil
}

func TestSiteResolver(t *testing.T) {
	s := testsite.New(t)
	Register(testResolver{})
	res := resolve(t, newX(t, Options{}), core.Request{PageURL: s.Page("/site-resolver-test/some-title---12345.html")})
	if res.Resolver != "site:test" || res.Title != "From API" || res.URL != s.Page(testsite.PathMedia) {
		t.Errorf("got %s %q %s", res.Resolver, res.Title, res.URL)
	}
	if c := oneCand(t, res, testsite.PathMedia); c.Source != "site:test:api" {
		t.Errorf("source %s", c.Source)
	}
}

const ytdlpJSON = `{
  "title": "From yt-dlp",
  "formats": [
    {"format_id": "hls-360", "protocol": "m3u8_native", "url": "SITE/hls/v360/index.m3u8", "manifest_url": "SITE/hls/master.m3u8",
     "height": 360, "http_headers": {"Referer": "SITE/mse/page.html", "User-Agent": "YtUA"}},
    {"format_id": "hls-720", "protocol": "m3u8_native", "url": "SITE/hls/v720/index.m3u8", "manifest_url": "SITE/hls/master.m3u8", "height": 720},
    {"format_id": "dash-v", "protocol": "http_dash_segments", "url": "SITE/dash/v.mp4", "vcodec": "avc1", "acodec": "none"},
    {"format_id": "mp4-360", "protocol": "https", "url": "SITE/media/full.mp4", "vcodec": "avc1", "acodec": "mp4a", "width": 640, "height": 360},
    {"format_id": "mp4-180", "protocol": "https", "url": "SITE/media/small.mp4", "vcodec": "avc1", "acodec": "mp4a", "width": 320, "height": 180},
    {"format_id": "audio", "protocol": "https", "url": "SITE/media/audio.m4a", "vcodec": "none", "acodec": "mp4a"}
  ]
}`

func TestYtDlpFake(t *testing.T) {
	s := testsite.New(t)
	bin, dir := fakeYtDlp(t, strings.ReplaceAll(ytdlpJSON, "SITE", s.URL()), 0)
	page := s.Page(testsite.PathMSEPage)
	res := resolve(t, newX(t, Options{YtDlpPath: bin, Proxy: ""}), core.Request{
		PageURL: page, Headers: core.Headers{Cookie: "a=1; b=two"},
	})
	if res.Resolver != StageYtDlp || res.Kind != core.KindHLS || res.URL != s.Page(testsite.PathHLSMaster) || res.Title != "MSE page" {
		dumpCands(t, res)
		t.Fatalf("got %s %s %s %q", res.Resolver, res.Kind, res.URL, res.Title)
	}
	if res.Headers.UserAgent != "YtUA" {
		t.Errorf("format http_headers not carried: %+v", res.Headers)
	}
	if len(cands(res, "audio.m4a")) != 0 || len(cands(res, "/dash/v.mp4")) != 0 {
		t.Error("audio-only / dash-segment formats should not become candidates")
	}
	if c := oneCand(t, res, testsite.PathSmall); c.Source != "ytdlp:format:mp4-180" {
		t.Errorf("progressive source %s", c.Source)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"-J\n", "--no-playlist\n", "--socket-timeout\n15\n", "--add-header\nReferer:" + page + "\n",
		"--user-agent\n" + DefaultUserAgent + "\n", "--cookies\n", "--\n" + page + "\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("args missing %q:\n%s", want, args)
		}
	}
	jar, _ := os.ReadFile(filepath.Join(dir, "cookies"))
	if !strings.HasPrefix(string(jar), "# Netscape HTTP Cookie File") || !strings.Contains(string(jar), "\tFALSE\t") ||
		!strings.Contains(string(jar), "\ta\t1\n") || !strings.Contains(string(jar), "\tb\ttwo\n") {
		t.Errorf("cookie file:\n%s", jar)
	}
}

func TestYtDlpMaxHeightAndFailure(t *testing.T) {
	s := testsite.New(t)
	x := newX(t, Options{})
	r := &run{e: x, page: mustURL(s.Page(testsite.PathMSEPage)), quality: core.Quality{MaxHeight: 200}}
	var info ytdlpInfo
	if err := jsonUnmarshal(strings.ReplaceAll(ytdlpJSON, "SITE", s.URL()), &info); err != nil {
		t.Fatal(err)
	}
	found := r.ytdlpFound(info)
	if len(found) != 3 || found[0].Kind != core.KindHLS || found[1].URL != s.Page(testsite.PathSmall) {
		t.Errorf("found %+v", found)
	}

	bin, dir := fakeYtDlp(t, "ERROR: Unsupported URL", 1)
	_, err := newX(t, Options{YtDlpPath: bin}).Resolve(context.Background(), core.Request{PageURL: s.Page(testsite.PathMSEPage)})
	if !errors.Is(err, ErrNoMedia) || !ran(dir) {
		t.Errorf("err = %v ran=%v", err, ran(dir))
	}
}

// The MSE page has nothing static: the browser stage must find the
// manifest, and yt-dlp must not run once it has. Without a browser hit,
// yt-dlp is the last resort.
func TestFallbackOrder(t *testing.T) {
	s := testsite.New(t)
	page := s.Page(testsite.PathMSEPage)
	bin, dir := fakeYtDlp(t, strings.ReplaceAll(ytdlpJSON, "SITE", s.URL()), 0)

	fb := &fakeBrowser{events: func(nav browserNav) []browserEvent {
		hdr := map[string]string{"Referer": nav.URL, "User-Agent": nav.UserAgent, "Cookie": "sid=browser"}
		evs := browserSaw("1", s.Page(testsite.PathHLSMaster), "application/vnd.apple.mpegurl", hdr)
		evs = append(evs, browserSaw("2", s.Page("/hls/v720/seg0.ts"), "video/mp2t", hdr)...)
		return append(evs, browserEvent{Kind: evCurrentSrc, URL: "blob:" + s.URL() + "/abc"})
	}}
	x := newX(t, Options{YtDlpPath: bin})
	x.browser = fb
	res := resolve(t, x, core.Request{PageURL: page, Headers: core.Headers{Cookie: "sid=client"}})
	if res.Resolver != StageBrowser || res.URL != s.Page(testsite.PathHLSMaster) || res.Headers.Cookie != "sid=browser" {
		dumpCands(t, res)
		t.Fatalf("got %s %s cookie=%q", res.Resolver, res.URL, res.Headers.Cookie)
	}
	if ran(dir) {
		t.Error("yt-dlp ran although the browser found a manifest")
	}
	if len(fb.navs) != 1 || fb.navs[0].Cookie != "sid=client" || fb.navs[0].UserAgent != DefaultUserAgent {
		t.Errorf("browser nav %+v", fb.navs)
	}
	if len(cands(res, "seg0.ts")) != 0 || len(cands(res, "blob:")) != 0 {
		t.Error("segments and blob: URLs must not become candidates")
	}
	// Order of sources: html ran (and found nothing) before the browser.
	if s.Hits(testsite.PathMSEPage) != 1 {
		t.Errorf("static stage did not fetch the page first")
	}

	x = newX(t, Options{YtDlpPath: bin})
	x.browser = &fakeBrowser{}
	res = resolve(t, x, core.Request{PageURL: page})
	if res.Resolver != StageYtDlp || !ran(dir) {
		t.Errorf("without a browser hit: resolver %s ran=%v", res.Resolver, ran(dir))
	}
}

func TestNoMediaErrorExplainsPageFetchFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	e := New(Options{YtDlpPath: "-"})
	_, err := e.Resolve(context.Background(), core.Request{PageURL: srv.URL + "/watch/1"})
	if !errors.Is(err, ErrNoMedia) || !strings.Contains(err.Error(), "page fetch failed: HTTP 403") {
		t.Fatalf("err = %v", err)
	}
}
