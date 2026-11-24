package extract

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Edge cases of validation that the fake site does not cover.
func TestValidateEdgeCases(t *testing.T) {
	webm := append([]byte("\x1A\x45\xDF\xA3\x9f\x42\x86\x81\x01\x42\x82\x84webm"), make([]byte, 400<<10)...)
	ts := make([]byte, 400<<10)
	for i := 0; i < len(ts); i += 188 {
		ts[i] = 0x47
	}
	mux := http.NewServeMux()
	serve := func(ctype string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if ctype != "" {
				w.Header().Set("Content-Type", ctype)
			} else {
				w.Header()["Content-Type"] = nil
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
		}
	}
	playlist := []byte("#EXTM3U\n#EXT-X-TARGETDURATION:20\n#EXTINF:20,\na.ts\n#EXT-X-ENDLIST\n")
	mux.Handle("/plain.m3u8", serve("text/plain", playlist))
	mux.Handle("/untyped.m3u8", serve("", playlist))
	mux.Handle("/notreally.m3u8", serve("text/plain", []byte("hello world")))
	mux.Handle("/mislabelled.m3u8", serve("application/vnd.apple.mpegurl", webm))
	mux.Handle("/v.webm", serve("video/webm", webm))
	mux.Handle("/v.ts", serve("video/mp2t", ts))
	mux.Handle("/octet", serve("application/octet-stream", webm))
	mux.HandleFunc("/norange.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			http.Error(w, "no", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "video/webm")
		_, _ = w.Write(webm)
	})
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	// /hops/N redirects N times (relative Locations) before serving media.
	mux.HandleFunc("/hops/", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hops/"))
		if n > 0 {
			http.Redirect(w, r, strconv.Itoa(n-1), http.StatusFound)
			return
		}
		serve("video/webm", webm)(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	x := newX(t, Options{})
	page := srv.URL + "/page.html"
	var media []core.MediaHint
	for _, p := range []string{"/plain.m3u8", "/untyped.m3u8", "/notreally.m3u8", "/mislabelled.m3u8", "/v.webm", "/v.ts", "/octet", "/norange.mp4", "/loop", "/hops/8", "/hops/9"} {
		media = append(media, core.MediaHint{URL: srv.URL + p})
	}
	r := &run{e: x, page: mustURL(page), client: mustClient(t, x), base: core.Headers{UserAgent: "UA"}, seen: map[string]*cand{}}
	var cs []*cand
	for _, h := range media {
		cs = append(cs, r.add(r.newCand(h.URL, StageHint, StageHint, nil, "")))
	}
	r.validateAll(context.Background(), cs)
	want := map[string]struct {
		ok     bool
		reason string
		ext    string
	}{
		"/plain.m3u8":       {true, "hls media playlist", "mp4"},
		"/untyped.m3u8":     {true, "hls media playlist", "mp4"},
		"/notreally.m3u8":   {false, "text/plain is not media", ""},
		"/mislabelled.m3u8": {false, "but body looks like webm", ""},
		"/v.webm":           {true, "video/webm webm", "webm"},
		"/v.ts":             {true, "video/mp2t ts", "mp4"},
		"/octet":            {true, "application/octet-stream webm", "webm"},
		"/norange.mp4":      {true, "video/webm webm", "webm"},
		"/loop":             {false, "too many redirects", ""},
		"/hops/8":           {true, "video/webm webm", "webm"},
		"/hops/9":           {false, "too many redirects", ""},
	}
	for _, c := range cs {
		p := strings.TrimPrefix(c.URL, srv.URL)
		w := want[p]
		if c.Accepted != w.ok || !strings.Contains(c.Reason, w.reason) {
			t.Errorf("%s: accepted=%v reason=%q, want %v %q", p, c.Accepted, c.Reason, w.ok, w.reason)
		}
		if w.ok && c.ext() != w.ext {
			t.Errorf("%s: ext %q, want %q", p, c.ext(), w.ext)
		}
	}
	if d := cs[0].duration; d != 20 {
		t.Errorf("media playlist duration %v", d)
	}
}

func mustClient(t *testing.T, x *Extractor) *http.Client {
	c, err := x.httpClient()
	if err != nil {
		t.Fatal(err)
	}
	return c
}
