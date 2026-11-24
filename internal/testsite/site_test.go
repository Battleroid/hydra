package testsite

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

var srcRE = regexp.MustCompile(`<source src="([^"]+)"`)

func get(t *testing.T, u string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header[k] = []string{v}
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func streamURL(t *testing.T, s *Site) string {
	t.Helper()
	resp := get(t, s.Page(PathLux), map[string]string{"User-Agent": "test"})
	body, _ := io.ReadAll(resp.Body)
	m := srcRE.FindStringSubmatch(string(body))
	if m == nil {
		t.Fatalf("no <source> in page")
	}
	return strings.ReplaceAll(m[1], "&amp;", "&")
}

func TestLuxGate(t *testing.T) {
	s := New(t)
	u := streamURL(t, s)
	ua := "Mozilla/5.0"

	if r := get(t, u, map[string]string{"User-Agent": ""}); r.StatusCode != 403 {
		t.Errorf("no UA: got %d, want 403", r.StatusCode)
	}
	r := get(t, u, map[string]string{"User-Agent": ua})
	loc := r.Header.Get("Location")
	if r.StatusCode != 302 || !strings.HasPrefix(loc, PathDecoyPrefix) {
		t.Fatalf("no Referer: got %d %q, want 302 to decoy", r.StatusCode, loc)
	}
	if d := get(t, s.URL()+loc, map[string]string{"User-Agent": ua}); d.StatusCode != 403 {
		t.Errorf("decoy: got %d", d.StatusCode)
	}
	r = get(t, u, map[string]string{"User-Agent": ua, "Referer": "https://elsewhere.example/"})
	if !strings.HasPrefix(r.Header.Get("Location"), PathDecoyPrefix) {
		t.Errorf("foreign Referer should go to decoy, got %q", r.Header.Get("Location"))
	}
	r = get(t, u, map[string]string{"User-Agent": ua, "Referer": s.Page(PathLux)})
	loc = r.Header.Get("Location")
	if r.StatusCode != 302 || !strings.HasPrefix(loc, PathMedia+"?") {
		t.Fatalf("good Referer: got %d %q", r.StatusCode, loc)
	}
	m := get(t, s.URL()+loc, map[string]string{"User-Agent": ua, "Range": "bytes=0-1023"})
	if m.StatusCode != 206 || m.Header.Get("Content-Type") != "video/mp4" || !strings.HasPrefix(m.Header.Get("Content-Range"), "bytes 0-1023/") {
		t.Fatalf("media: %d %q %q", m.StatusCode, m.Header.Get("Content-Type"), m.Header.Get("Content-Range"))
	}
	if n := s.BytesServed(PathMedia); n != 1024 {
		t.Errorf("BytesServed = %d, want 1024", n)
	}

	s.Expire()
	if r := get(t, u, map[string]string{"User-Agent": ua, "Referer": s.Page(PathLux)}); r.StatusCode != 403 {
		t.Errorf("expired: got %d, want 403", r.StatusCode)
	}
	if r := get(t, s.URL()+loc, map[string]string{"User-Agent": ua}); r.StatusCode != 403 {
		t.Errorf("expired media URL: got %d, want 403", r.StatusCode)
	}
	if r := get(t, s.Page(PathMedia), map[string]string{"User-Agent": ua}); r.StatusCode != 200 {
		t.Errorf("unsigned media URL: got %d, want 200", r.StatusCode)
	}
	s.Reset()
	s.SetTTL(-time.Second)
	if r := get(t, streamURL(t, s), map[string]string{"User-Agent": ua, "Referer": s.Page(PathLux)}); r.StatusCode != 403 {
		t.Errorf("negative TTL: got %d, want 403", r.StatusCode)
	}
	if s.Hits(PathLux) != 1 || s.Hits(PathMedia) != 0 {
		t.Errorf("counters: hits=%d bytes=%d", s.Hits(PathLux), s.BytesServed(PathMedia))
	}
}

func TestRoutes(t *testing.T) {
	s := New(t)
	ua := map[string]string{"User-Agent": "t"}
	for _, c := range []struct {
		url    string
		hdr    map[string]string
		status int
		ctype  string
	}{
		{s.Page(PathHLSMaster), ua, 200, "application/vnd.apple.mpegurl"},
		{s.Page("/hls/v720/index.m3u8"), ua, 200, "application/vnd.apple.mpegurl"},
		{s.Page("/hls/v720/seg0.ts"), ua, 200, "video/mp2t"},
		{s.Page(PathAdMaster), ua, 200, "application/vnd.apple.mpegurl"},
		{s.Page("/ads/preroll/v180/index.m3u8"), ua, 200, "application/vnd.apple.mpegurl"},
		{s.Page(PathHTMLMedia), ua, 200, "text/html; charset=utf-8"},
		{s.Page(PathDRM), ua, 200, "application/dash+xml"},
		{s.Page("/cf-thumbs/5/f/3/a/9/a.mp4/a.mp4-9b.jpg"), ua, 200, "image/jpeg"},
		{s.CDNURL() + PathPlayer, ua, 403, ""},
		{s.CDNURL() + PathPlayer, map[string]string{"Referer": s.Page(PathEmbedPage)}, 200, "text/html; charset=utf-8"},
		{s.Page(PathCookiePage), ua, 403, ""},
		{s.Page(PathCookiePage), map[string]string{"Cookie": CookieName + "=" + CookieValue}, 200, "text/html; charset=utf-8"},
	} {
		r := get(t, c.url, c.hdr)
		if r.StatusCode != c.status || (c.ctype != "" && r.Header.Get("Content-Type") != c.ctype) {
			t.Errorf("%s: %d %q, want %d %q", c.url, r.StatusCode, r.Header.Get("Content-Type"), c.status, c.ctype)
		}
	}
}
