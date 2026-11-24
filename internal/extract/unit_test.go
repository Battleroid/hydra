package extract

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

func TestSiteOf(t *testing.T) {
	for host, want := range map[string]string{
		"www.example.com":       "example.com",
		"cdn.example.com":   "example.com",
		"cdn.example.co.uk:443": "example.co.uk",
		"127.0.0.1:8080":        "127.0.0.1",
		"[::1]:80":              "::1",
		"localhost:1234":        "localhost",
		"foo.github.io":         "foo.github.io",
	} {
		if got := siteOf(host); got != want {
			t.Errorf("siteOf(%q) = %q, want %q", host, got, want)
		}
	}
	if siteOf("www.example.com") != siteOf("cdn.example.com") || siteOf("a.github.io") == siteOf("b.github.io") {
		t.Error("same-site grouping is wrong")
	}
}

func TestExtOf(t *testing.T) {
	for raw, want := range map[string]string{
		"https://x/v/5f3a9c1d2e4b7.mp4?md5=a&expires=1":       "mp4",
		"https://x/cf-thumbs/6/6/a.mp4/a.mp4-9b.jpg":          "",
		"https://x/cf-thumbs/6/6/a.mp4/a.mp4-":                "",
		"https://x/get_file/1/abc/12000/12345/12345.mp4/?r=1": "mp4", // KVS trailing slash
		"https://x/a.mp4//":                                   "",
		"https://x/hls/MASTER.M3U8":                           "m3u8",
		"https://x/manifest.mpd":                              "mpd",
		"https://x/seg.ts":                                    "ts",
		"https://x/watch?v=a.mp4":                             "",
		"https://x/page.html":                                 "",
	} {
		u, _ := url.Parse(raw)
		if got := extOf(u); got != want {
			t.Errorf("extOf(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestSniff(t *testing.T) {
	ts := make([]byte, 400)
	ts[0], ts[188] = 0x47, 0x47
	for name, c := range map[string]struct {
		b    []byte
		want string
	}{
		"mp4":      {[]byte("\x00\x00\x00\x20ftypisom"), "mp4"},
		"fmp4":     {[]byte("\x00\x00\x00\x18stypmsdh"), "fmp4"},
		"moof":     {[]byte("\x00\x00\x00\x18moof...."), "fmp4"},
		"ts":       {ts, "ts"},
		"webm":     {[]byte("\x1A\x45\xDF\xA3\x9f\x42\x86\x81\x01\x42\x82\x84webm"), "webm"},
		"mkv":      {[]byte("\x1A\x45\xDF\xA3\x9f\x42\x86\x81\x01\x42\x82\x88matroska"), "mkv"},
		"flv":      {[]byte("FLV\x01\x05"), "flv"},
		"hls":      {[]byte("\xEF\xBB\xBF#EXTM3U\n"), "hls"},
		"dash":     {[]byte(`<?xml version="1.0"?>` + "\n<!-- generated -->\n<MPD xmlns=\"x\">"), "dash"},
		"html":     {[]byte("<!doctype html><html>"), ""},
		"jpeg":     {[]byte("\xFF\xD8\xFF\xE0\x00\x10JFIF"), ""},
		"short ts": {[]byte{0x47, 0, 0}, ""},
	} {
		if got := sniff(c.b); got != c.want {
			t.Errorf("%s: sniff = %q, want %q", name, got, c.want)
		}
	}
}

func TestPickVariant(t *testing.T) {
	vs := []Variant{
		{URL: "360", Width: 640, Height: 360, Bandwidth: 900},
		{URL: "720", Width: 1280, Height: 720, Bandwidth: 2800, FPS: 30},
		{URL: "720hi", Width: 1280, Height: 720, Bandwidth: 3500, FPS: 30},
		{URL: "1080p60", Width: 1920, Height: 1080, Bandwidth: 6000, FPS: 60},
	}
	for _, c := range []struct {
		q    core.Quality
		want string
	}{
		{core.Quality{}, "720hi"},
		{core.Quality{HighFPS: true}, "1080p60"},
		{core.Quality{MaxHeight: 480}, "360"},
		{core.Quality{MaxHeight: 240}, "360"}, // nothing fits: smallest
		{core.Quality{MaxHeight: 1080, HighFPS: true}, "1080p60"},
	} {
		if got := pickVariant(vs, c.q); got == nil || got.URL != c.want {
			t.Errorf("%+v: got %+v, want %s", c.q, got, c.want)
		}
	}
	if pickVariant(nil, core.Quality{}) != nil {
		t.Error("empty variants")
	}
}

func TestRankRules(t *testing.T) {
	mk := func(u string, h int, dur float64, size int64) *cand {
		c := &cand{}
		c.URL, c.Height, c.duration, c.Size, c.Kind = u, h, dur, size, core.KindDirect
		c.accept("ok")
		return c
	}
	r := &run{quality: core.Quality{MaxHeight: 480}}
	short := mk("short", 1080, 6, 5<<20)
	over := mk("over", 720, 600, 50<<20)
	fits := mk("fits", 360, 600, 10<<20)
	unknown := mk("unknown", 0, 0, 2<<20)
	r.cands = []*cand{short, over, fits, unknown}
	best := r.rank()
	if best != fits {
		t.Errorf("best = %s", best.URL)
	}
	if short.Accepted || !strings.Contains(short.Reason, "ad or preview") {
		t.Errorf("short clip: %+v", short.Candidate)
	}
	if !over.Accepted || over.Score >= fits.Score || unknown.Score >= fits.Score {
		t.Errorf("scores over=%v fits=%v unknown=%v", over.Score, fits.Score, unknown.Score)
	}
	if !strings.HasSuffix(fits.Reason, "; selected") || !strings.HasSuffix(over.Reason, "; outscored") {
		t.Errorf("reasons %q / %q", fits.Reason, over.Reason)
	}
	// Ranking twice must not stack suffixes.
	r.rank()
	if strings.Count(fits.Reason, "selected") != 1 {
		t.Errorf("reason %q", fits.Reason)
	}

	// A hint beats an equal regex match.
	r = &run{}
	a, b := mk("regex", 360, 0, 1<<20), mk("hint", 360, 0, 1<<20)
	b.clientHint = true
	r.cands = []*cand{a, b}
	if r.rank() != b {
		t.Error("client hint bonus")
	}
}

func TestURLFilter(t *testing.T) {
	for raw, want := range map[string]string{
		"https://cdn.example.com/v/1080/movie.mp4":           "",
		"https://pubads.g.doubleclick.net/x.mp4":             "ad/tracker",
		"https://site.com/ads/preroll/master.m3u8":           "ad/tracker",
		"https://site.com/videos/trailer_1080.mp4":           "preview",
		"https://site.com/previews/a.mp4":                    "preview",
		"https://site.com/teaser.mp4":                        "preview",
		"https://site.com/videos/the-trailer-park-boys.html": "preview",
		"https://site.com/v/previewer-2.mp4":                 "",
		"ftp://site.com/a.mp4":                               "unsupported scheme",
	} {
		u, _ := url.Parse(raw)
		got := urlFilter(u)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("urlFilter(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestScanDoc(t *testing.T) {
	page, _ := url.Parse("https://www.example.com/watch/1")
	doc := `<html><head><base href="https://static.example.com/p/">
<title> Page Title </title>
<meta property="og:title" content="OG Title">
<meta property="og:video:url" content="https://cdn.example.com/og/stream">
<meta property="og:video:type" content="video/mp4">
<meta name="twitter:player:stream" content="https://cdn.example.com/tw.mp4">
<script type="application/ld+json">{"@context":"https://schema.org","@graph":[{"@type":"VideoObject","contentUrl":"https://cdn.example.com/ld.m3u8","embedUrl":"https://player.example.net/embed/9"}]}</script>
</head><body>
<div class="player" data-hls="rel/data.m3u8"></div>
<div data-src="lazy.jpg"></div>
<video data-setup='{"sources":[{"src":"\/setup\/v.mp4","type":"video/mp4"}]}'><source src="src.webm" type="video/webm"><source src="/typed?id=7" type="video/mp4"><source src="/untyped?id=8"></video>
<picture><source src="pic.webp"></picture>
<audio src="/a/x"></audio>
<iframe src="//embed.example.org/e/1"></iframe>
<script>
var p = {file:"https:\/\/cdn.example.com\/js\/a.m3u8", alt:'https://cdn.example.com/js/b.mp4', rel: "/js/c.mpd?x=1"};
var kt = {video_url: 'function/0/https://cdn.example.com/get_file/1/h/1/1.mp4/'};
var thumbs = ["https://cdn.example.com/t/a.mp4/a.mp4-3.jpg"];
</script></body></html>`
	s := scanDoc([]byte(doc), page)
	r := &run{page: page, seen: map[string]*cand{}, base: core.Headers{UserAgent: "UA"}}
	out := r.docCandidates(s, "html:", page.String())
	got := map[string]string{}
	for _, c := range out {
		got[c.URL] = c.Source
	}
	want := map[string]string{
		"https://cdn.example.com/og/stream":             "html:og",
		"https://cdn.example.com/tw.mp4":                "html:twitter",
		"https://cdn.example.com/ld.m3u8":               "html:jsonld",
		"https://static.example.com/p/rel/data.m3u8":    "html:data-attr",
		"https://static.example.com/setup/v.mp4":        "html:data-config",
		"https://static.example.com/p/src.webm":         "html:source",
		"https://static.example.com/typed?id=7":         "html:source",
		"https://static.example.com/a/x":                "html:audio",
		"https://cdn.example.com/js/a.m3u8":             "html:script",
		"https://cdn.example.com/js/b.mp4":              "html:script",
		"https://static.example.com/js/c.mpd?x=1":       "html:script",
		"https://cdn.example.com/get_file/1/h/1/1.mp4/": "html:script",
	}
	for u, src := range want {
		if got[u] != src {
			t.Errorf("%s: source %q, want %q", u, got[u], src)
		}
	}
	for u := range got {
		if _, ok := want[u]; !ok {
			t.Errorf("unexpected candidate %s (%s)", u, got[u])
		}
	}
	// Rejected-by-path entries are recorded, not returned.
	var thumb *cand
	for _, c := range r.cands {
		if strings.Contains(c.URL, "a.mp4-3.jpg") {
			thumb = c
		}
		if strings.Contains(c.URL, "untyped") || strings.Contains(c.URL, "lazy.jpg") || strings.Contains(c.URL, "pic.webp") {
			t.Errorf("should be ignored: %s", c.URL)
		}
	}
	if thumb == nil || thumb.Accepted || !thumb.rejected {
		t.Errorf("thumbnail not recorded as rejected: %+v", thumb)
	}
	if s.title != "Page Title" || s.ogTitle != "OG Title" {
		t.Errorf("titles %q %q", s.title, s.ogTitle)
	}
	if len(s.iframes) != 2 || s.iframes[0] != "https://player.example.net/embed/9" || s.iframes[1] != "//embed.example.org/e/1" {
		t.Errorf("iframes %v", s.iframes)
	}
}

func TestInspectDefaults(t *testing.T) {
	m, err := inspectHLS("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:2.0,\na.ts\n#EXTINF:1.5,\nb.ts\n#EXT-X-ENDLIST\n", "https://x/v/i.m3u8")
	if err != nil || m.Master || m.Live || m.DRM || m.Duration != 3.5 || m.Encryption != "AES-128" {
		t.Errorf("media playlist %+v %v", m, err)
	}
	m, _ = inspectHLS("#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://k\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXTINF:2,\na.ts\n", "https://x/")
	if !m.DRM || !m.Live {
		t.Errorf("fairplay %+v", m)
	}
	m, _ = inspectHLS("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=640x360\nlow/i.m3u8\n", "https://x/hls/master.m3u8")
	if !m.Master || len(m.Variants) != 1 || m.Variants[0].URL != "https://x/hls/low/i.m3u8" || m.Variants[0].Height != 360 {
		t.Errorf("master %+v", m)
	}
	if _, err := inspectHLS("<html>", ""); err == nil {
		t.Error("non-playlist accepted")
	}
	d, err := inspectDASH([]byte(`<MPD type="static" mediaPresentationDuration="PT1H2M3.5S"><Period><AdaptationSet mimeType="video/mp4"><Representation bandwidth="5" width="1920" height="1080" frameRate="30000/1001"/></AdaptationSet><AdaptationSet mimeType="audio/mp4"><Representation bandwidth="1"/></AdaptationSet></Period></MPD>`), "https://x/m.mpd")
	if err != nil || d.DRM || d.Duration != 3723.5 || len(d.Variants) != 1 || len(d.Audio) != 1 || d.Variants[0].FPS < 29.9 || d.Variants[0].FPS > 30 {
		t.Errorf("dash %+v %v", d, err)
	}
}

func TestBrowserCollector(t *testing.T) {
	now := time.Unix(1000, 0)
	b := newBrowserCollector()
	b.now = func() time.Time { return now }
	page := "https://site.example/watch/1"
	emit := func(evs ...browserEvent) {
		for _, e := range evs {
			b.emit(e)
		}
	}
	// Extra-info can arrive before the request; both are merged.
	emit(browserEvent{Kind: evRequestExtra, RequestID: "m", Headers: map[string]string{"Cookie": "cf=1", "Referer": page, "origin": "https://site.example"}})
	emit(browserEvent{Kind: evRequest, RequestID: "m", URL: "https://cdn.example/m.m3u8", Headers: map[string]string{"User-Agent": "BrowserUA"}})
	if b.done() {
		t.Fatal("done before any manifest")
	}
	emit(browserEvent{Kind: evResponse, RequestID: "m", URL: "https://cdn.example/m.m3u8?tok=1", MimeType: "application/vnd.apple.mpegurl", Status: 200})
	emit(
		browserEvent{Kind: evResponse, RequestID: "s1", URL: "https://cdn.example/seg-1.ts", MimeType: "video/mp2t", Status: 200},
		browserEvent{Kind: evResponse, RequestID: "s2", URL: "https://cdn.example/v/init.mp4", MimeType: "video/mp4", Status: 200},
		browserEvent{Kind: evResponse, RequestID: "s3", URL: "https://cdn.example/v/chunk-3.m4s", MimeType: "video/iso.segment", Status: 200},
		browserEvent{Kind: evResponse, RequestID: "x", URL: "https://cdn.example/gone.mp4", MimeType: "video/mp4", Status: 404},
		browserEvent{Kind: evResponse, RequestID: "d", URL: "https://cdn.example/full.mp4", MimeType: "video/mp4", Status: 206},
		browserEvent{Kind: evResponse, RequestID: "d2", URL: "https://cdn.example/full.mp4", MimeType: "video/mp4", Status: 206},
		browserEvent{Kind: evResponse, RequestID: "mpd", URL: "https://cdn.example/x/manifest", MimeType: "application/dash+xml", Status: 200},
		browserEvent{Kind: evResponse, RequestID: "img", URL: "https://cdn.example/a.mp4/a.mp4-1.jpg", MimeType: "image/jpeg", Status: 200},
		browserEvent{Kind: evCurrentSrc, URL: "blob:https://site.example/1-2-3"},
		browserEvent{Kind: evCurrentSrc, URL: "https://cdn.example/direct.webm"},
	)
	now = now.Add(time.Second)
	if b.done() {
		t.Error("done 1s after the manifest; want 2s")
	}
	now = now.Add(time.Second)
	if !b.done() {
		t.Error("not done 2s after the manifest")
	}
	found := b.found(page, "DefaultUA")
	var urls []string
	for _, f := range found {
		urls = append(urls, f.URL+"|"+f.Kind)
	}
	want := []string{
		"https://cdn.example/m.m3u8?tok=1|hls",
		"https://cdn.example/x/manifest|dash",
		"https://cdn.example/full.mp4|direct",
		"https://cdn.example/direct.webm|direct",
	}
	if strings.Join(urls, " ") != strings.Join(want, " ") {
		t.Errorf("found\n  %v\nwant\n  %v", urls, want)
	}
	h := found[0].Headers
	if h.Cookie != "cf=1" || h.Referer != page || h.UserAgent != "BrowserUA" || h.Origin != "https://site.example" {
		t.Errorf("manifest headers %+v", h)
	}
	if h := found[3].Headers; h.Referer != page || h.UserAgent != "DefaultUA" || h.Cookie != "" {
		t.Errorf("currentSrc headers %+v", h)
	}
}
