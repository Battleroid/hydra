package extract

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// adPatterns are substrings of ad and tracking hosts/paths (from the
// video-grabber detector, plus common pre-roll paths).
var adPatterns = []string{
	"doubleclick.net", "googlesyndication", "imasdk.googleapis", "/adserv",
	"adservice.", "2mdn.net", "moatads", "scorecardresearch", "/vast",
	"innovid.com", "spotxchange", "teads.tv", "adsafeprotected",
	"/ads/", "/ad/", "/adverts/", "/advert/", "preroll", "pre-roll", "/vpaid",
	"exoclick", "trafficjunky", "juicyads", "adnxs.com", "/banners/",
}

var previewRE = regexp.MustCompile(`(?i)(^|[/_.\-])(previews?|trailers?|teasers?)([/_.\-]|$)`)

// urlFilter rejects a candidate from its URL alone (no request made).
func urlFilter(u *url.URL) string {
	if u == nil {
		return "unparseable URL"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Sprintf("unsupported scheme %q", u.Scheme)
	}
	lower := strings.ToLower(u.Host + u.Path)
	for _, p := range adPatterns {
		if strings.Contains(lower, p) {
			return fmt.Sprintf("ad/tracker URL (matches %q)", p)
		}
	}
	if m := previewRE.FindStringSubmatch(u.Path); m != nil {
		return fmt.Sprintf("preview clip (path contains %q)", m[2])
	}
	return ""
}

// rank applies the cross-candidate rules and returns the best accepted
// candidate, or nil.
func (r *run) rank() *cand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rankLocked()
}

func (r *run) rankLocked() *cand {
	longest := 0.0
	for _, c := range r.cands {
		if c.Accepted && c.duration > longest {
			longest = c.duration
		}
	}
	var best *cand
	for _, c := range r.cands {
		if !c.Accepted {
			c.Score = 0
			continue
		}
		if longest >= shortDuration && c.duration > 0 && c.duration < shortDuration {
			c.reject("only %.1fs while a %.0fs candidate exists (ad or preview)", c.duration, longest)
			c.Score = 0
			continue
		}
		c.Score = r.score(c)
		if best == nil || c.Score > best.Score {
			best = c
		}
	}
	for _, c := range r.cands {
		if !c.Accepted {
			continue
		}
		c.Reason = strings.TrimSuffix(strings.TrimSuffix(c.Reason, "; selected"), "; outscored")
		if c == best {
			c.Reason += "; selected"
		} else {
			c.Reason += "; outscored"
		}
	}
	return best
}

// score orders accepted candidates: anything within MaxHeight beats anything
// over it; then height (smaller wins over the cap), then bandwidth or size,
// then a bonus for client hints and structural sources.
func (r *run) score(c *cand) float64 {
	mh := r.quality.MaxHeight
	h := c.Height
	var s float64
	if mh > 0 && h > mh {
		s = 1000 - float64(h)/10
	} else {
		s = 1e6 + float64(h)*1000
	}
	switch {
	case c.bw > 0:
		s += min(float64(c.bw)/10000, 900)
	case c.Size > 0:
		s += min(float64(c.Size)/(100<<10), 900)
	}
	if !r.quality.HighFPS && c.fps > 31 {
		s -= 50
	}
	if c.clientHint {
		s += 100
	}
	if c.structural {
		s += 50
	}
	return s
}
