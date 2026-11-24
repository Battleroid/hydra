package extract

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// chromedpDriver drives a headless-shell sidecar over CDP.
type chromedpDriver struct{ url string }

// playJS presses the usual play controls and starts every <video> muted.
const playJS = `(() => {
  for (const s of ['.vjs-big-play-button', '.jw-icon-playback', '.jw-display-icon-container',
                   '[aria-label*=play i]', '.plyr__control--overlaid', '.fp-play', '.play-button']) {
    const el = document.querySelector(s);
    if (el) { try { el.click(); } catch (e) {} }
  }
  for (const v of document.querySelectorAll('video, audio')) {
    v.muted = true;
    try { const p = v.play(); if (p && p.catch) p.catch(() => {}); } catch (e) {}
  }
  return true;
})()`

// videoRectJS returns the centre of the first visible video (or play
// button) for a trusted mouse click, or null.
const videoRectJS = `(() => {
  for (const s of ['.vjs-big-play-button', '.jw-icon-playback', 'video', '[aria-label*=play i]']) {
    const el = document.querySelector(s);
    if (!el) continue;
    const r = el.getBoundingClientRect();
    if (r.width > 0 && r.height > 0) return [r.left + r.width / 2, r.top + r.height / 2];
  }
  return null;
})()`

const currentSrcJS = `Array.from(document.querySelectorAll('video, audio')).map(v => v.currentSrc || v.src || '').filter(Boolean)`

func cdpHeaders(h network.Headers) map[string]string {
	m := make(map[string]string, len(h))
	for k, v := range h {
		m[k] = fmt.Sprint(v)
	}
	return m
}

func parseCookieHeader(s string) []*http.Cookie {
	cs, err := http.ParseCookie(s)
	if err != nil {
		// Be lenient with odd values: split by hand.
		cs = nil
		for _, part := range strings.Split(s, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && k != "" {
				cs = append(cs, &http.Cookie{Name: k, Value: v})
			}
		}
	}
	return cs
}

func (d *chromedpDriver) Browse(ctx context.Context, nav browserNav, emit func(browserEvent), done func() bool) error {
	actx, cancelA := remote.NewAllocator(ctx, d.url)
	defer cancelA()
	// A fresh browser context per Browse: cookies and cache from one job
	// never reach the next, and the proxy applies per job.
	cctx, cancelC := chromedp.NewContext(actx, chromedp.WithNewBrowserContext(func(p *target.CreateBrowserContextParams) {
		p.ProxyServer = nav.Proxy
	}))
	defer cancelC()

	if err := chromedp.Listen(cctx, func(ev any) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			if e.Request != nil {
				emit(browserEvent{Kind: evRequest, RequestID: string(e.RequestID), URL: e.Request.URL, Headers: cdpHeaders(e.Request.Headers)})
			}
		case *network.EventRequestWillBeSentExtraInfo:
			emit(browserEvent{Kind: evRequestExtra, RequestID: string(e.RequestID), Headers: cdpHeaders(e.Headers)})
		case *network.EventResponseReceived:
			if e.Response != nil {
				emit(browserEvent{Kind: evResponse, RequestID: string(e.RequestID), URL: e.Response.URL, MimeType: e.Response.MimeType, Status: int(e.Response.Status)})
			}
		}
	}); err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	if _, err := chromedp.Call(cctx, network.Enable, network.EnableParams{}); err != nil {
		return fmt.Errorf("network.enable: %w", err)
	}
	if nav.UserAgent != "" {
		if _, err := chromedp.Call(cctx, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{UserAgent: nav.UserAgent, AcceptLanguage: "en-US,en"}); err != nil {
			return fmt.Errorf("user agent: %w", err)
		}
	}
	if nav.Cookie != "" {
		var params []*network.CookieParam
		for _, c := range parseCookieHeader(nav.Cookie) {
			params = append(params, &network.CookieParam{Name: c.Name, Value: c.Value, URL: nav.URL})
		}
		if len(params) > 0 {
			if _, err := chromedp.Call(cctx, network.SetCookies, network.SetCookiesParams{Cookies: params}); err != nil {
				return fmt.Errorf("cookies: %w", err)
			}
		}
	}
	// Page.navigate returns once the navigation commits; waiting for load is
	// pointless because players keep fetching long after it.
	if _, err := chromedp.Call(cctx, page.Navigate, page.NavigateParams{URL: nav.URL, Referrer: nav.Referer}); err != nil {
		return fmt.Errorf("navigate: %w", err)
	}

	deadline := time.Now().Add(nav.Wait)
	start := time.Now()
	clicked := false
	nextPlay := start.Add(1500 * time.Millisecond)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if srcs, err := chromedp.Run(cctx, chromedp.Evaluate[[]string](currentSrcJS)); err == nil {
			for _, s := range srcs {
				emit(browserEvent{Kind: evCurrentSrc, URL: s})
			}
		}
		if done() || time.Now().After(deadline) {
			return nil
		}
		if time.Now().After(nextPlay) {
			if !clicked {
				// One trusted click: some players ignore synthetic ones.
				if xy, err := chromedp.Run(cctx, chromedp.Evaluate[[]float64](videoRectJS)); err == nil && len(xy) == 2 {
					_ = chromedp.Do(cctx, chromedp.MouseClickXY(xy[0], xy[1]))
				}
				clicked = true
			}
			_, _ = chromedp.Run(cctx, chromedp.Evaluate[bool](playJS))
			nextPlay = time.Now().Add(3 * time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
