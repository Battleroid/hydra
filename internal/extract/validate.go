package extract

import (
	"bytes"
	"context"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const (
	sniffBytes      = 4096
	maxManifestSize = 5 << 20
)

// validateAll validates cands concurrently (bounded), after the URL-only
// filters that need no network.
func (r *run) validateAll(ctx context.Context, cands []*cand) {
	sem := make(chan struct{}, validateParallel)
	var wg sync.WaitGroup
	for _, c := range cands {
		if c.rejected || c.done {
			continue
		}
		if reason := urlFilter(c.u); reason != "" {
			c.reject("%s", reason)
			continue
		}
		wg.Add(1)
		go func(c *cand) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				c.reject("not validated: %v", ctx.Err())
				return
			}
			defer func() { <-sem }()
			vctx, cancel := context.WithTimeout(ctx, validateTimeout)
			defer cancel()
			r.validate(vctx, c)
			c.done = true
			r.e.logf("debug", "extract: %s %s accepted=%v %s", c.Source, c.URL, c.Accepted, c.Reason)
		}(c)
	}
	wg.Wait()
}

// mediaContentTypes are the Content-Types a media response may carry.
var mediaContentTypes = map[string]bool{
	"application/vnd.apple.mpegurl": true,
	"application/x-mpegurl":         true,
	"audio/mpegurl":                 true,
	"audio/x-mpegurl":               true,
	"application/dash+xml":          true,
	"application/octet-stream":      true,
	"binary/octet-stream":           true,
}

func isMediaType(ct string) bool {
	return mediaContentTypes[ct] || strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/")
}

// sniff identifies a container or manifest from its first bytes.
func sniff(b []byte) string {
	switch {
	case len(b) >= 8 && string(b[4:8]) == "ftyp":
		return "mp4"
	case len(b) >= 8 && (string(b[4:8]) == "moof" || string(b[4:8]) == "styp" || string(b[4:8]) == "sidx"):
		return "fmp4"
	case len(b) >= 189 && b[0] == 0x47 && b[188] == 0x47:
		return "ts"
	case len(b) >= 4 && bytes.Equal(b[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}):
		// The DocType element sits in the EBML header.
		if bytes.Contains(b[:min(len(b), 64)], []byte("webm")) {
			return "webm"
		}
		return "mkv"
	case len(b) >= 3 && string(b[:3]) == "FLV":
		return "flv"
	}
	t := bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF"))
	t = bytes.TrimLeft(t, " \t\r\n")
	if bytes.HasPrefix(t, []byte("#EXTM3U")) {
		return "hls"
	}
	// <MPD after an optional XML prolog and comments.
	for bytes.HasPrefix(t, []byte("<?")) || bytes.HasPrefix(t, []byte("<!--")) {
		end := []byte("?>")
		if bytes.HasPrefix(t, []byte("<!--")) {
			end = []byte("-->")
		}
		i := bytes.Index(t, end)
		if i < 0 {
			return ""
		}
		t = bytes.TrimLeft(t[i+len(end):], " \t\r\n")
	}
	if bytes.HasPrefix(t, []byte("<MPD")) {
		return "dash"
	}
	return ""
}

// contentTotal returns the full size from Content-Range, else Content-Length
// on a 200, else 0.
func contentTotal(resp *http.Response) int64 {
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64); err == nil {
				return n
			}
		}
		return 0
	}
	if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		return resp.ContentLength
	}
	return 0
}

func shortPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	p := u.Host + u.Path
	if len(p) > 80 {
		p = p[:77] + "..."
	}
	return p
}

// validate proves a candidate with a ranged GET and fills what it learns.
func (r *run) validate(ctx context.Context, c *cand) {
	f, err := do(ctx, r.client, c.URL, c.hdr, c.cookieSite, map[string]string{
		"Range": "bytes=0-4095", "Accept": "*/*", "Accept-Language": "en-US,en;q=0.5",
	})
	if err == nil && (f.resp.StatusCode == http.StatusMethodNotAllowed || f.resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
		f.close()
		f, err = do(ctx, r.client, c.URL, c.hdr, c.cookieSite, map[string]string{"Accept": "*/*"})
	}
	if err != nil {
		c.reject("request failed: %v", err)
		return
	}
	defer f.close()
	resp := f.resp
	c.final = f.final
	c.FinalURL = f.final
	c.sent = f.sent

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		reason := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if len(f.hops) > 0 {
			reason += fmt.Sprintf(" after %d redirect(s) to %s", len(f.hops), shortPath(f.final))
			if resp.StatusCode >= 400 {
				reason += " (likely a decoy: the server wanted a different Referer, UA or cookie)"
			}
		}
		c.reject("%s", reason)
		return
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	ct = strings.ToLower(ct)
	c.ctype = ct
	head, err := readCapped(resp.Body, sniffBytes)
	if err != nil && len(head) == 0 {
		c.reject("read failed: %v", err)
		return
	}
	if ct == "text/html" || ct == "application/xhtml+xml" {
		c.reject("served %s (a web page, not media)", ct)
		return
	}
	magic := sniff(head)
	c.magic = magic
	manifest := magic == "hls" || magic == "dash"
	// Deviation from the strict type list: plenty of origins serve playlists
	// as text/plain or untyped, so those pass when the body is a manifest.
	if !isMediaType(ct) && (!manifest || (ct != "text/plain" && ct != "")) {
		c.reject("Content-Type %s is not media", orNone(ct))
		return
	}
	if magic == "" {
		c.reject("content (%s) does not look like media: no known magic bytes", orNone(ct))
		return
	}
	if k := kindFromType(ct); (k == core.KindHLS || k == core.KindDASH) && k != magic {
		c.reject("Content-Type %s but body looks like %s", ct, magic)
		return
	}

	if manifest {
		c.Kind = magic
		body := head
		if resp.StatusCode == http.StatusOK {
			rest, err := readCapped(resp.Body, maxManifestSize-int64(len(head)))
			if err != nil {
				c.reject("manifest read failed: %v", err)
				return
			}
			body = append(body, rest...)
		} else if total := contentTotal(resp); total == 0 || total > int64(len(head)) {
			full, err := r.fetchBody(ctx, c.final, c.hdr, c.cookieSite)
			if err != nil {
				c.reject("manifest fetch failed: %v", err)
				return
			}
			body = full
		}
		r.inspectManifest(ctx, c, body)
		return
	}

	c.Kind = core.KindDirect
	c.Size = contentTotal(resp)
	if c.Size > 0 && c.Size < minDirect {
		c.reject("only %d bytes: too small for a video (thumbnail or preview)", c.Size)
		return
	}
	if r.e.opts.Hooks.Probe != nil {
		pi, err := r.e.opts.Hooks.Probe(ctx, c.final, c.sent, r.e.opts.Proxy)
		if err != nil {
			r.e.logf("warn", "extract: probe %s: %v", c.final, err)
		} else if pi != nil {
			c.probe = pi
			c.Width, c.Height = pi.Width, pi.Height
			c.duration, c.fps = pi.Duration, pi.FPS
		}
	}
	c.accept("%s %s, %s", orNone(ct), magic, sizeText(c.Size))
}

func orNone(s string) string {
	if s == "" {
		return "no Content-Type"
	}
	return s
}

func sizeText(n int64) string {
	if n <= 0 {
		return "size unknown"
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// fetchBody GETs a whole (small) document with the candidate's headers.
func (r *run) fetchBody(ctx context.Context, u string, h core.Headers, cookieSite string) ([]byte, error) {
	f, err := do(ctx, r.client, u, h, cookieSite, map[string]string{"Accept": "*/*"})
	if err != nil {
		return nil, err
	}
	defer f.close()
	if f.resp.StatusCode < 200 || f.resp.StatusCode > 299 {
		return nil, fmt.Errorf("HTTP %d", f.resp.StatusCode)
	}
	return readCapped(f.resp.Body, maxManifestSize)
}

func (r *run) inspect(kind string, body []byte, base string) (*Manifest, error) {
	h := r.e.opts.Hooks
	if kind == core.KindHLS {
		if h.InspectHLS != nil {
			return h.InspectHLS(string(body), base)
		}
		return inspectHLS(string(body), base)
	}
	if h.InspectDASH != nil {
		return h.InspectDASH(body, base)
	}
	return inspectDASH(body, base)
}

func (r *run) inspectManifest(ctx context.Context, c *cand, body []byte) {
	m, err := r.inspect(c.Kind, body, c.final)
	if err != nil {
		c.reject("%s manifest did not parse: %v", c.Kind, err)
		return
	}
	c.manifest = m
	if m.DRM {
		c.drm = true
		c.reject("DRM-protected %s (%s)", c.Kind, orNone2(m.Encryption, "ContentProtection"))
		return
	}
	c.duration = m.Duration
	if v := pickVariant(m.Variants, r.quality); v != nil {
		c.variant = v
		c.Width, c.Height, c.fps, c.bw = v.Width, v.Height, v.FPS, v.Bandwidth
	}
	if len(m.Audio) > 0 {
		a := m.Audio[0]
		for i := range m.Audio {
			if m.Audio[i].Bandwidth > a.Bandwidth {
				a = m.Audio[i]
			}
		}
		c.audio = &a
	}
	// HLS masters carry neither duration nor keys; the chosen media
	// playlist does, and it is what the downloader will fetch.
	if c.Kind == core.KindHLS && m.Master && c.variant != nil {
		vb, err := r.fetchBody(ctx, c.variant.URL, c.hdr, c.cookieSite)
		if err != nil {
			c.reject("variant playlist %s: %v", shortPath(c.variant.URL), err)
			return
		}
		vm, err := r.inspect(core.KindHLS, vb, c.variant.URL)
		if err != nil {
			c.reject("variant playlist did not parse: %v", err)
			return
		}
		if vm.DRM {
			c.drm = true
			c.reject("DRM-protected hls (%s)", orNone2(vm.Encryption, "key"))
			return
		}
		c.duration = vm.Duration
		m.Live = m.Live || vm.Live
	}
	what := "media playlist"
	if m.Master {
		what = fmt.Sprintf("master, %d variants", len(m.Variants))
	}
	live := ""
	if m.Live {
		live = ", live"
	}
	c.accept("%s %s%s", c.Kind, what, live)
}

func orNone2(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// pickVariant chooses the variant the downloader should take: within
// MaxHeight when any fits, fps <= 31 unless HighFPS (when any fits), then
// most pixels, then bandwidth.
func pickVariant(vs []Variant, q core.Quality) *Variant {
	if len(vs) == 0 {
		return nil
	}
	pool := vs
	if q.MaxHeight > 0 {
		var in []Variant
		for _, v := range pool {
			if v.Height > 0 && v.Height <= q.MaxHeight {
				in = append(in, v)
			}
		}
		if len(in) > 0 {
			pool = in
		} else {
			// Nothing fits: take the smallest so the cap is honoured as
			// closely as possible.
			best := pool[0]
			for _, v := range pool[1:] {
				if v.Height > 0 && (best.Height == 0 || v.Height < best.Height) {
					best = v
				}
			}
			return &best
		}
	}
	if !q.HighFPS {
		var lo []Variant
		for _, v := range pool {
			if v.FPS <= 31 {
				lo = append(lo, v)
			}
		}
		if len(lo) > 0 {
			pool = lo
		}
	}
	best := pool[0]
	for _, v := range pool[1:] {
		pb, pv := best.Width*best.Height, v.Width*v.Height
		if pv > pb || (pv == pb && v.Bandwidth > best.Bandwidth) {
			best = v
		}
	}
	return &best
}
