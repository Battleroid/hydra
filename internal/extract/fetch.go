package extract

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const maxHops = 8

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// httpClient returns a client that never follows redirects itself: every hop
// is made by do so the headers survive it.
func (e *Extractor) httpClient() (*http.Client, error) {
	if h := e.opts.Hooks.HTTPClient; h != nil {
		c, err := h(e.opts.Proxy)
		if err != nil {
			return nil, err
		}
		cp := *c
		cp.CheckRedirect = noRedirect
		cp.Jar = nil
		return &cp, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.clients[e.opts.Proxy]; ok {
		return c, nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 20 * time.Second
	if e.opts.Proxy != "" {
		pu, err := url.Parse(e.opts.Proxy)
		if err != nil {
			return nil, errors.New("invalid proxy URL") // the parse error would quote its password
		}
		tr.Proxy = http.ProxyURL(pu)
	} else {
		tr.Proxy = nil
	}
	c := &http.Client{Transport: tr, CheckRedirect: noRedirect}
	e.clients[e.opts.Proxy] = c
	return c, nil
}

// siteOf is the registrable domain (eTLD+1) of a host; IPs and names the
// public suffix list cannot split (localhost) are their own site.
func siteOf(host string) string {
	h := strings.ToLower(host)
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if net.ParseIP(h) != nil {
		return h
	}
	s, err := publicsuffix.EffectiveTLDPlusOne(strings.TrimSuffix(h, "."))
	if err != nil {
		return h
	}
	return s
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

type hop struct {
	URL    string
	Status int
}

type fetched struct {
	resp  *http.Response
	final string
	hops  []hop // redirects followed, in order
	sent  core.Headers
}

func (f *fetched) close() {
	if f != nil && f.resp != nil {
		_ = f.resp.Body.Close()
	}
}

// drain discards a small (redirect) body so the connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	_ = resp.Body.Close()
}

// do GETs rawURL following up to maxHops redirects by hand. Every hop carries
// the same UA, Referer and Origin; Cookie and Authorization only go to hosts
// on cookieSite. extra headers (Range, Accept) are sent on every hop.
func do(ctx context.Context, client *http.Client, rawURL string, h core.Headers, cookieSite string, extra map[string]string) (*fetched, error) {
	cur, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	refOrigin := originOf(h.Referer)
	refSite := ""
	if ru, err := url.Parse(h.Referer); err == nil {
		refSite = siteOf(ru.Host)
	}
	f := &fetched{}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur.String(), nil)
		if err != nil {
			return nil, err
		}
		sent := core.Headers{UserAgent: h.UserAgent, Referer: h.Referer}
		// Set explicitly even when empty: an empty value suppresses Go's
		// default UA instead of announcing a bot.
		req.Header["User-Agent"] = []string{h.UserAgent}
		if h.Referer != "" {
			req.Header.Set("Referer", h.Referer)
		}
		origin := h.Origin
		if origin == "" && refOrigin != "" && refSite != "" && siteOf(cur.Host) != refSite {
			origin = refOrigin
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
			sent.Origin = origin
		}
		if cookieSite != "" && siteOf(cur.Host) == cookieSite {
			if h.Cookie != "" {
				req.Header.Set("Cookie", h.Cookie)
				sent.Cookie = h.Cookie
			}
			if h.Authorization != "" {
				req.Header.Set("Authorization", h.Authorization)
				sent.Authorization = h.Authorization
			}
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		f.resp, f.final, f.sent = resp, cur.String(), sent
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || resp.StatusCode == http.StatusNotModified {
			return f, nil
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			return f, nil
		}
		drain(resp)
		next, err := cur.Parse(loc)
		if err != nil {
			return nil, fmt.Errorf("bad redirect Location %q: %w", loc, err)
		}
		f.hops = append(f.hops, hop{URL: next.String(), Status: resp.StatusCode})
		if len(f.hops) > maxHops {
			return nil, fmt.Errorf("too many redirects (more than %d)", maxHops)
		}
		cur = next
	}
}

// readCapped reads at most n bytes of body.
func readCapped(r io.Reader, n int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, n))
}
