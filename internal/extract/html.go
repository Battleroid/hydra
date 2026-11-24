package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const (
	pageAccept     = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
	acceptLanguage = "en-US,en;q=0.5"
	maxPageSize    = 5 << 20
	maxIframes     = 3
	maxPathRejects = 20 // per document, so thumbnail galleries don't flood the list
)

// rawFind is a URL found in a document, before resolution.
type rawFind struct {
	raw        string
	where      string // video | source | audio | og | twitter | jsonld | data-attr | script
	typ        string // MIME type from a type attribute, or implicit for <video src>
	structural bool
}

type docScan struct {
	base    *url.URL
	hasBase bool
	finds   []rawFind
	iframes []string
	title   string
	ogTitle string
	ogType  string
}

// dataAttrs are attributes players keep media URLs in.
var dataAttrs = map[string]bool{
	"data-src": true, "data-video": true, "data-hls": true, "data-dash": true, "data-mp4": true,
	"data-m3u8": true, "data-file": true, "data-url": true, "data-stream": true,
	"data-video-src": true, "data-video-url": true, "data-source": true,
}

// configAttrs hold JSON player configs (video.js data-setup and friends).
var configAttrs = map[string]bool{"data-setup": true, "data-config": true, "data-options": true, "data-settings": true}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

func textOf(n *html.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	}
	return b.String()
}

// scanDoc walks a parsed document collecting media URLs, iframes and titles.
func scanDoc(body []byte, docURL *url.URL) *docScan {
	s := &docScan{base: docURL}
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return s
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			s.element(n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	// og:video:type applies to the og:video URLs of the same document.
	if s.ogType != "" {
		for i := range s.finds {
			if s.finds[i].where == "og" && s.finds[i].typ == "" {
				s.finds[i].typ = s.ogType
			}
		}
	}
	return s
}

func (s *docScan) element(n *html.Node) {
	switch n.Data {
	case "base":
		// The first <base href> applies to the whole document; URLs are
		// resolved after the walk, so order does not matter.
		if href := attr(n, "href"); href != "" && !s.hasBase {
			if u, err := s.base.Parse(href); err == nil {
				s.base, s.hasBase = u, true
			}
		}
	case "title":
		if s.title == "" {
			s.title = strings.TrimSpace(textOf(n))
		}
	case "meta":
		key := strings.ToLower(attr(n, "property"))
		if key == "" {
			key = strings.ToLower(attr(n, "name"))
		}
		content := attr(n, "content")
		switch key {
		case "og:title":
			if s.ogTitle == "" {
				s.ogTitle = content
			}
		case "og:video", "og:video:url", "og:video:secure_url":
			s.add(rawFind{raw: content, where: "og", structural: true})
		case "og:video:type":
			s.ogType = content
		case "twitter:player:stream":
			s.add(rawFind{raw: content, where: "twitter", structural: true})
		}
	case "video", "audio":
		implicit := n.Data + "/*"
		if src := attr(n, "src"); src != "" {
			s.add(rawFind{raw: src, where: n.Data, typ: implicit, structural: true})
		}
	case "source":
		if p := n.Parent; p != nil && (p.Data == "video" || p.Data == "audio") {
			src := attr(n, "src")
			if src == "" {
				src = attr(n, "data-src")
			}
			if src != "" {
				s.add(rawFind{raw: src, where: "source", typ: attr(n, "type"), structural: true})
			}
		}
	case "iframe":
		src := attr(n, "src")
		if src == "" || src == "about:blank" {
			src = attr(n, "data-src")
		}
		if src != "" {
			s.iframes = append(s.iframes, src)
		}
	case "script":
		typ := strings.ToLower(attr(n, "type"))
		body := textOf(n)
		if typ == "application/ld+json" {
			s.jsonLD(body)
			return
		}
		if typ == "" || strings.Contains(typ, "javascript") || strings.Contains(typ, "json") || typ == "module" {
			s.scanText(body, "script")
		}
	}
	for _, a := range n.Attr {
		switch {
		case dataAttrs[a.Key] && n.Data != "source" && n.Data != "img":
			s.add(rawFind{raw: strings.TrimSpace(a.Val), where: "data-attr", structural: true})
		case configAttrs[a.Key]:
			s.scanText(a.Val, "data-config")
		}
	}
}

func (s *docScan) add(f rawFind) {
	if f.raw != "" {
		s.finds = append(s.finds, f)
	}
}

func (s *docScan) jsonLD(body string) {
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case []any:
			for _, x := range t {
				walk(x)
			}
		case map[string]any:
			if isVideoObject(t["@type"]) {
				typ, _ := t["encodingFormat"].(string)
				if !strings.Contains(typ, "/") {
					typ = ""
				}
				if u, ok := t["contentUrl"].(string); ok {
					s.add(rawFind{raw: u, where: "jsonld", typ: typ, structural: true})
				}
				if u, ok := t["embedUrl"].(string); ok && u != "" {
					if pu, err := s.base.Parse(u); err == nil && extOf(pu) != "" {
						s.add(rawFind{raw: u, where: "jsonld", structural: true})
					} else {
						s.iframes = append(s.iframes, u)
					}
				}
			}
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(v)
}

func isVideoObject(t any) bool {
	switch v := t.(type) {
	case string:
		return v == "VideoObject"
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok && s == "VideoObject" {
				return true
			}
		}
	}
	return false
}

var (
	jsUnescaper = strings.NewReplacer(`\/`, `/`, `/`, `/`, `/`, `/`, `\x2F`, `/`, `\x2f`, `/`,
		`&`, `&`, `\x26`, `&`, `&amp;`, `&`, "function/0/", "")
	absURLRE  = regexp.MustCompile("(?i)https?://[^\\s\"'<>\\\\`]+")
	protoRE   = regexp.MustCompile(`(?i)["'](//[a-z0-9.-]+\.[a-z]{2,}(?::\d+)?/[^\s"'<>\\]*)["']`)
	relPathRE = regexp.MustCompile(`(?i)["'](/?[a-z0-9_\-./%~+]*\.(?:m3u8|mpd|mp4|m4v|webm|mov|mkv|flv|ts)/?(?:\?[^\s"'<>\\]*)?)["']`)
	mediaToks = regexp.MustCompile(`(?i)\.(m3u8|mpd|mp4|m4v|webm|mov|mkv|flv)\b`)
)

// scanText finds URLs in script bodies and JSON configs after undoing the
// usual JSON/JS escaping and kt_player's function/0/ prefix. Only URLs that
// mention a media extension are kept; the path rule decides the rest.
func (s *docScan) scanText(text, where string) {
	text = jsUnescaper.Replace(text)
	var found []string
	for _, m := range absURLRE.FindAllString(text, -1) {
		found = append(found, strings.TrimRight(m, ",;)]}"))
	}
	for _, re := range []*regexp.Regexp{protoRE, relPathRE} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			found = append(found, m[1])
		}
	}
	for _, u := range found {
		if mediaToks.MatchString(u) || strings.Contains(strings.ToLower(u), ".ts") {
			s.add(rawFind{raw: u, where: where})
		}
	}
}

// candidates turns a scan into candidates, applying the path rule: a URL is
// kept only if its path ends in a media extension, or it came from a
// structural source with a media type.
func (r *run) docCandidates(s *docScan, prefix, referer string) []*cand {
	var out []*cand
	rejects := 0
	for _, f := range s.finds {
		lower := strings.ToLower(f.raw)
		if strings.HasPrefix(lower, "blob:") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mediasource:") {
			continue
		}
		u, err := s.base.Parse(f.raw)
		if err != nil {
			continue
		}
		source := prefix + f.where
		ext := extOf(u)
		tk := kindFromType(f.typ)
		if ext == "" && (!f.structural || tk == "") {
			if mediaToks.MatchString(f.raw) && rejects < maxPathRejects {
				rejects++
				c := r.newCand(u.String(), source, StageHTML, nil, referer)
				c.structural = f.structural
				c.reject("path does not end in a media extension")
				r.add(c)
			}
			continue
		}
		c := r.newCand(u.String(), source, StageHTML, nil, referer)
		c.structural = f.structural
		c.typeHint = f.typ
		if c.Kind == "" {
			c.Kind = tk
		}
		if c = r.add(c); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (r *run) htmlStage(ctx context.Context) []*cand {
	pctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	body, final, media := r.fetchPage(pctx, r.page.String(), r.req.Headers.Referer)
	if media != "" {
		c := r.newCand(r.page.String(), StagePage+":content-type", StagePage, nil, r.req.Headers.Referer)
		if c = r.add(c); c != nil {
			return []*cand{c}
		}
		return nil
	}
	if body == nil {
		return nil
	}
	s := scanDoc(body, final)
	if s.ogTitle != "" {
		r.setTitle(s.ogTitle)
	}
	r.setTitle(s.title)
	out := r.docCandidates(s, StageHTML+":", final.String())

	seen := map[string]bool{}
	followed := 0
	for _, raw := range s.iframes {
		if followed >= maxIframes || pctx.Err() != nil {
			break
		}
		u, err := s.base.Parse(raw)
		if err != nil || seen[u.String()] || urlFilter(u) != "" {
			continue
		}
		seen[u.String()] = true
		if extOf(u) != "" {
			// An iframe pointing straight at media.
			c := r.newCand(u.String(), StageHTML+":iframe", StageHTML, nil, final.String())
			if c = r.add(c); c != nil {
				out = append(out, c)
			}
			continue
		}
		followed++
		ib, ifinal, imedia := r.fetchPage(pctx, u.String(), final.String())
		if imedia != "" {
			c := r.newCand(u.String(), StageHTML+":iframe", StageHTML, nil, final.String())
			if c = r.add(c); c != nil {
				out = append(out, c)
			}
			continue
		}
		if ib == nil {
			continue
		}
		is := scanDoc(ib, ifinal)
		out = append(out, r.docCandidates(is, StageHTML+":iframe:", ifinal.String())...)
	}
	return out
}

// fetchPage GETs a document with browser-like headers. It returns the body
// and final URL, or a non-empty media kind when the URL turned out to be
// media itself (the body is then not read).
func (r *run) fetchPage(ctx context.Context, u, referer string) ([]byte, *url.URL, string) {
	h := core.Headers{UserAgent: r.base.UserAgent, Referer: referer, Cookie: r.base.Cookie, Authorization: r.base.Authorization}
	f, err := do(ctx, r.client, u, h, siteOf(r.page.Host), map[string]string{"Accept": pageAccept, "Accept-Language": acceptLanguage})
	if err != nil {
		r.e.logf("warn", "extract: fetch %s: %v", u, err)
		r.notePageErr(u, err.Error())
		return nil, nil, ""
	}
	defer f.close()
	if f.resp.StatusCode < 200 || f.resp.StatusCode > 299 {
		r.e.logf("warn", "extract: fetch %s: HTTP %d", u, f.resp.StatusCode)
		r.notePageErr(u, fmt.Sprintf("HTTP %d", f.resp.StatusCode))
		return nil, nil, ""
	}
	ct, _, _ := mime.ParseMediaType(f.resp.Header.Get("Content-Type"))
	if k := kindFromType(ct); k != "" || ct == "application/octet-stream" || ct == "binary/octet-stream" {
		return nil, nil, orNone2(k, core.KindDirect)
	}
	body, err := readCapped(f.resp.Body, maxPageSize)
	if err != nil && len(body) == 0 {
		r.e.logf("warn", "extract: read %s: %v", u, err)
		return nil, nil, ""
	}
	final, err := url.Parse(f.final)
	if err != nil {
		return nil, nil, ""
	}
	return body, final, ""
}
