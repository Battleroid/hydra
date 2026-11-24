package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const maxProgressive = 3

func lookupYtDlp(p string) string {
	switch p {
	case "-":
		return ""
	case "":
		if found, err := exec.LookPath("yt-dlp"); err == nil {
			return found
		}
		return ""
	}
	return p
}

type ytdlpFormat struct {
	FormatID    string            `json:"format_id"`
	URL         string            `json:"url"`
	ManifestURL string            `json:"manifest_url"`
	Protocol    string            `json:"protocol"`
	Ext         string            `json:"ext"`
	VCodec      string            `json:"vcodec"`
	ACodec      string            `json:"acodec"`
	Width       int               `json:"width"`
	Height      int               `json:"height"`
	FPS         float64           `json:"fps"`
	TBR         float64           `json:"tbr"`
	Filesize    int64             `json:"filesize"`
	HTTPHeaders map[string]string `json:"http_headers"`
}

type ytdlpInfo struct {
	Title string `json:"title"`
	ytdlpFormat
	Formats []ytdlpFormat `json:"formats"`
}

// netscapeCookies renders a Cookie header as a cookies.txt for the page's
// site (subdomains included).
func netscapeCookies(cookie, host string) string {
	var b strings.Builder
	b.WriteString("# Netscape HTTP Cookie File\n")
	domain, sub := "."+siteOf(host), "TRUE"
	if site := siteOf(host); net.ParseIP(site) != nil || !strings.Contains(site, ".") {
		domain, sub = site, "FALSE" // IPs and single-label hosts have no subdomains
	}
	exp := time.Now().Add(24 * time.Hour).Unix()
	for _, c := range parseCookieHeader(cookie) {
		fmt.Fprintf(&b, "%s\t%s\t/\tFALSE\t%d\t%s\t%s\n", domain, sub, exp, c.Name, c.Value)
	}
	return b.String()
}

func (r *run) ytdlpArgs(cookieFile string) []string {
	ref := r.req.Headers.Referer
	if ref == "" {
		ref = r.page.String()
	}
	args := []string{"-J", "--no-playlist", "--no-warnings", "--socket-timeout", "15"}
	if r.e.opts.Proxy != "" {
		args = append(args, "--proxy", r.e.opts.Proxy)
	}
	args = append(args, "--add-header", "Referer:"+ref, "--user-agent", r.base.UserAgent)
	if cookieFile != "" {
		args = append(args, "--cookies", cookieFile)
	}
	return append(args, "--", r.page.String())
}

func (r *run) ytdlpStage(ctx context.Context) []*cand {
	if r.e.ytdlp == "" {
		return nil
	}
	cookieFile := ""
	if r.base.Cookie != "" {
		f, err := os.CreateTemp("", "hydra-cookies-*.txt")
		if err == nil {
			_, werr := f.WriteString(netscapeCookies(r.base.Cookie, r.page.Host))
			cerr := f.Close()
			if werr == nil && cerr == nil {
				cookieFile = f.Name()
			}
			defer func() { _ = os.Remove(f.Name()) }()
		}
	}
	cmd := exec.CommandContext(ctx, r.e.ytdlp, r.ytdlpArgs(cookieFile)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		r.e.logf("warn", "extract: yt-dlp: %v: %s", err, msg)
		return nil
	}
	var info ytdlpInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		r.e.logf("warn", "extract: yt-dlp output: %v", err)
		return nil
	}
	r.setTitle(info.Title)
	var out []*cand
	for _, f := range r.ytdlpFound(info) {
		c := r.fromFound(f, StageYtDlp, "")
		if f.Headers != nil && f.Headers.Cookie != "" && c.u != nil {
			c.cookieSite = siteOf(c.u.Host)
		}
		if c = r.add(c); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func ytdlpHeaders(h map[string]string) *core.Headers {
	if len(h) == 0 {
		return nil
	}
	l := lowerKeys(h)
	return &core.Headers{Referer: l["referer"], Origin: l["origin"], UserAgent: l["user-agent"], Cookie: l["cookie"], Authorization: l["authorization"]}
}

// ytdlpFound picks from yt-dlp's formats: every distinct manifest, plus the
// best few progressive formats that carry both audio and video (within
// MaxHeight first).
func (r *run) ytdlpFound(info ytdlpInfo) []Found {
	formats := info.Formats
	if len(formats) == 0 && (info.URL != "" || info.ManifestURL != "") {
		formats = []ytdlpFormat{info.ytdlpFormat}
	}
	var out []Found
	seen := map[string]bool{}
	var prog []ytdlpFormat
	for _, f := range formats {
		switch {
		case f.ManifestURL != "" && strings.HasPrefix(f.Protocol, "m3u8"):
			if !seen[f.ManifestURL] {
				seen[f.ManifestURL] = true
				out = append(out, Found{URL: f.ManifestURL, Kind: core.KindHLS, Headers: ytdlpHeaders(f.HTTPHeaders), Source: "hls", Structural: true})
			}
		case f.ManifestURL != "" && (f.Protocol == "http_dash_segments" || f.Protocol == "dash"):
			if !seen[f.ManifestURL] {
				seen[f.ManifestURL] = true
				out = append(out, Found{URL: f.ManifestURL, Kind: core.KindDASH, Headers: ytdlpHeaders(f.HTTPHeaders), Source: "dash", Structural: true})
			}
		case (f.Protocol == "http" || f.Protocol == "https" || f.Protocol == "") && f.URL != "" &&
			f.VCodec != "none" && f.ACodec != "none":
			prog = append(prog, f)
		}
	}
	mh := r.quality.MaxHeight
	fits := func(f ytdlpFormat) bool { return mh <= 0 || f.Height <= mh }
	sort.SliceStable(prog, func(i, j int) bool {
		a, b := prog[i], prog[j]
		if fits(a) != fits(b) {
			return fits(a)
		}
		if a.Height != b.Height {
			if fits(a) {
				return a.Height > b.Height
			}
			return a.Height < b.Height
		}
		return a.TBR > b.TBR
	})
	for i, f := range prog {
		if i >= maxProgressive {
			break
		}
		out = append(out, Found{URL: f.URL, Kind: core.KindDirect, Headers: ytdlpHeaders(f.HTTPHeaders), Source: "format:" + f.FormatID, Structural: true, Width: f.Width, Height: f.Height})
	}
	return out
}
