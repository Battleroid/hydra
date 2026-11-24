package extract

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// newX builds an Extractor for tests: yt-dlp and the browser are off unless
// the test turns them on.
func newX(t *testing.T, opts Options) *Extractor {
	t.Helper()
	if opts.YtDlpPath == "" {
		opts.YtDlpPath = "-"
	}
	if opts.Timeout == 0 {
		opts.Timeout = 30 * time.Second
	}
	opts.Logf = func(level, format string, args ...any) { t.Logf(level+": "+format, args...) }
	return New(opts)
}

func resolve(t *testing.T, x *Extractor, req core.Request) *core.Resolved {
	t.Helper()
	res, err := x.Resolve(context.Background(), req)
	if err != nil {
		dumpCands(t, res)
		t.Fatalf("Resolve(%s): %v", req.PageURL, err)
	}
	return res
}

func dumpCands(t *testing.T, res *core.Resolved) {
	t.Helper()
	if res == nil {
		return
	}
	for _, c := range res.Candidates {
		t.Logf("  cand %-22s accepted=%-5v score=%-9.0f %s -> %s", c.Source, c.Accepted, c.Score, c.URL, c.Reason)
	}
}

// cands returns candidates whose URL contains sub.
func cands(res *core.Resolved, sub string) []core.Candidate {
	var out []core.Candidate
	for _, c := range res.Candidates {
		if strings.Contains(c.URL, sub) {
			out = append(out, c)
		}
	}
	return out
}

func oneCand(t *testing.T, res *core.Resolved, sub string) core.Candidate {
	t.Helper()
	cs := cands(res, sub)
	if len(cs) != 1 {
		dumpCands(t, res)
		t.Fatalf("want exactly one candidate containing %q, got %d", sub, len(cs))
	}
	return cs[0]
}

// ffprobeHook stands in for media's Probe.
func ffprobeHook(ctx context.Context, u string, h core.Headers, _ string) (*ProbeInfo, error) {
	args := []string{"-v", "error", "-print_format", "json", "-show_streams", "-show_format"}
	if h.UserAgent != "" {
		args = append(args, "-user_agent", h.UserAgent)
	}
	if h.Referer != "" {
		args = append(args, "-referer", h.Referer)
	}
	out, err := exec.CommandContext(ctx, "ffprobe", append(args, u)...).Output()
	if err != nil {
		return nil, err
	}
	var v struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Rate      string `json:"r_frame_rate"`
		} `json:"streams"`
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, err
	}
	pi := &ProbeInfo{Format: v.Format.Name}
	pi.Duration, _ = strconv.ParseFloat(v.Format.Duration, 64)
	for _, s := range v.Streams {
		switch s.CodecType {
		case "video":
			pi.VCodec, pi.Width, pi.Height, pi.FPS = s.CodecName, s.Width, s.Height, parseFrameRate(s.Rate)
		case "audio":
			pi.ACodec = s.CodecName
		}
	}
	return pi, nil
}

// fakeYtDlp writes a shell script that records its argv (and a copy of the
// --cookies file) and prints out. It returns the script path and its dir.
func fakeYtDlp(t *testing.T, out string, exit int) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out.json"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
D='` + dir + `'
: > "$D/ran"
printf '%s\n' "$@" > "$D/args"
prev=""
for a in "$@"; do
  if [ "$prev" = "--cookies" ]; then cp "$a" "$D/cookies"; fi
  prev="$a"
done
cat "$D/out.json"
exit ` + strconv.Itoa(exit) + "\n"
	p := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p, dir
}

func ran(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "ran"))
	return err == nil
}

// fakeBrowser replays canned events, as chromedp would deliver them.
type fakeBrowser struct {
	events func(nav browserNav) []browserEvent
	navs   []browserNav
}

func (f *fakeBrowser) Browse(ctx context.Context, nav browserNav, emit func(browserEvent), done func() bool) error {
	f.navs = append(f.navs, nav)
	if f.events != nil {
		for _, ev := range f.events(nav) {
			emit(ev)
		}
	}
	return nil
}

// browserSaw fakes the network events of a player fetching u.
func browserSaw(id, u, mimeType string, hdr map[string]string) []browserEvent {
	return []browserEvent{
		{Kind: evRequest, RequestID: id, URL: u, Headers: map[string]string{"Referer": hdr["Referer"], "User-Agent": hdr["User-Agent"]}},
		{Kind: evRequestExtra, RequestID: id, Headers: hdr},
		{Kind: evResponse, RequestID: id, URL: u, MimeType: mimeType, Status: 200},
	}
}

func fileSize(t *testing.T, s *testsite.Site, name string) int64 {
	t.Helper()
	st, err := os.Stat(s.FixturePath(name))
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

var lookPath = exec.LookPath

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
