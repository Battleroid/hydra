package media

// End-to-end tests against real ffmpeg: tiny fixtures are generated at test
// time, served over HTTP, downloaded with Job.Run and checked with ffprobe.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

var (
	fixtureOnce sync.Once
	fixtureDir  string
	fixtureErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if fixtureDir != "" {
		_ = os.RemoveAll(fixtureDir)
	}
	os.Exit(code)
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	if FFmpegPath() == "" || FFprobePath() == "" {
		t.Skip("ffmpeg/ffprobe not on PATH")
	}
}

func ff(args ...string) error {
	cmd := exec.Command(FFmpegPath(), append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

// source returns lavfi inputs for a test clip: picture and/or tone.
func source(secs float64, fps int, video, audio bool) []string {
	var a []string
	d := strconv.FormatFloat(secs, 'f', 2, 64)
	if video {
		a = append(a, "-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=160x120:rate=%d:duration=%s", fps, d))
	}
	if audio {
		a = append(a, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+d)
	}
	if video {
		// Keyframe every 0.5s so the HLS/DASH muxers can cut there.
		a = append(a, "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-pix_fmt", "yuv420p",
			"-g", strconv.Itoa(fps/2), "-keyint_min", strconv.Itoa(fps/2), "-sc_threshold", "0")
	}
	if audio {
		a = append(a, "-c:a", "aac", "-b:a", "48k")
	}
	return a
}

func hlsArgs(dir string, fmp4 bool, init string) []string {
	a := []string{"-f", "hls", "-hls_time", "0.5", "-hls_playlist_type", "vod", "-hls_flags", "independent_segments"}
	if fmp4 {
		a = append(a, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", init,
			"-hls_segment_filename", filepath.Join(dir, strings.TrimSuffix(init, ".mp4")+"_%03d.m4s"))
	} else {
		a = append(a, "-hls_segment_filename", filepath.Join(dir, "s%03d.ts"))
	}
	return a
}

// fixtures builds every fixture once per test binary.
func fixtures(t *testing.T) string {
	t.Helper()
	needFFmpeg(t)
	fixtureOnce.Do(func() {
		fixtureDir, fixtureErr = os.MkdirTemp("", "hydra-media-fixtures-")
		if fixtureErr != nil {
			return
		}
		d := func(p string) string {
			full := filepath.Join(fixtureDir, p)
			_ = os.MkdirAll(full, 0o755)
			return full
		}
		type job struct{ args []string }
		jobs := []job{
			{append(source(2, 20, true, true), "-movflags", "+faststart", filepath.Join(fixtureDir, "plain.mp4"))},
			{append(append(source(2, 20, true, true), hlsArgs(d("ts"), false, "")...), filepath.Join(fixtureDir, "ts", "index.m3u8"))},
			{append(append(source(2, 20, true, true), hlsArgs(d("fmp4"), true, "init.mp4")...), filepath.Join(fixtureDir, "fmp4", "index.m3u8"))},
			{append(append(source(2, 20, true, false), hlsArgs(d("sep/video"), false, "")...), filepath.Join(fixtureDir, "sep", "video", "index.m3u8"))},
			{append(append(source(2, 20, false, true), hlsArgs(d("sep/audio"), false, "")...), filepath.Join(fixtureDir, "sep", "audio", "index.m3u8"))},
			{append(source(2, 20, true, true), "-f", "dash", "-seg_duration", "0.5", "-use_template", "1", "-use_timeline", "1",
				"-adaptation_sets", "id=0,streams=v id=1,streams=a", filepath.Join(d("dash"), "manifest.mpd"))},
			// Two splices with different inits and frame rates, joined below.
			{append(append(source(2, 20, true, false), hlsArgs(d("splice"), true, "a.mp4")...), filepath.Join(fixtureDir, "splice", "a.m3u8"))},
			{append(append(source(1, 30, true, false), hlsArgs(d("splice"), true, "b.mp4")...), filepath.Join(fixtureDir, "splice", "b.m3u8"))},
		}
		var wg sync.WaitGroup
		errs := make([]error, len(jobs))
		for i, jb := range jobs {
			wg.Add(1)
			go func(i int, args []string) { defer wg.Done(); errs[i] = ff(args...) }(i, jb.args)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				fixtureErr = e
				return
			}
		}
		fixtureErr = writeFixturePlaylists(fixtureDir)
	})
	if fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	return fixtureDir
}

// writeFixturePlaylists hand-writes the master and splice playlists.
func writeFixturePlaylists(dir string) error {
	// A master with a 1080p60 decoy (missing) that the 720 cap must skip, and
	// separate audio in a DEFAULT rendition.
	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,CHANNELS="1",URI="audio/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1920x1080,FRAME-RATE=60,AUDIO="aud"
missing/index.m3u8
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="subs/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=300000,RESOLUTION=160x120,FRAME-RATE=20,AUDIO="aud",SUBTITLES="subs"
video/index.m3u8
`
	if err := os.WriteFile(filepath.Join(dir, "sep", "master.m3u8"), []byte(master), 0o644); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "sep", "subs"), 0o755); err != nil {
		return err
	}
	subs := map[string]string{
		"en.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nen0.vtt\n#EXTINF:1,\nen1.vtt\n#EXT-X-ENDLIST\n",
		"en0.vtt": "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:00.100 --> 00:00:00.900\nFirst cue\n",
		"en1.vtt": "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:01.100 --> 00:00:01.900\nSecond cue\n",
	}
	for name, body := range subs {
		if err := os.WriteFile(filepath.Join(dir, "sep", "subs", name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i, name := range []string{"a.m3u8", "b.m3u8"} {
		raw, err := os.ReadFile(filepath.Join(dir, "splice", name))
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(l, "#EXT-X-MAP") || strings.HasPrefix(l, "#EXTINF") || (l != "" && !strings.HasPrefix(l, "#")) {
				b.WriteString(l + "\n")
			}
		}
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return os.WriteFile(filepath.Join(dir, "splice", "joined.m3u8"), []byte(b.String()), 0o644)
}

// serveFixtures serves the fixture tree, with /r/<manifest> redirecting to
// /<manifest>.
func serveFixtures(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, "/r/"); ok {
			// Only manifests redirect: a segment resolved against the requested
			// URL instead of the final one lands here and 404s.
			if !strings.HasSuffix(rest, ".m3u8") && !strings.HasSuffix(rest, ".mpd") {
				http.NotFound(w, r)
				return
			}
			http.Redirect(w, r, "/"+rest, http.StatusFound)
			return
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type probed struct {
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
	Streams []struct {
		CodecType string `json:"codec_type"`
	} `json:"streams"`
}

func probeFile(t *testing.T, path string) (dur float64, video, audio bool) {
	dur, video, audio, _ = probeStreams(t, path)
	return dur, video, audio
}

func probeStreams(t *testing.T, path string) (dur float64, video, audio, subs bool) {
	t.Helper()
	out, err := exec.Command(FFprobePath(), "-v", "error", "-print_format", "json",
		"-show_entries", "format=duration:stream=codec_type", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var p probed
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	dur, _ = strconv.ParseFloat(p.Format.Duration, 64)
	for _, s := range p.Streams {
		video = video || s.CodecType == "video"
		audio = audio || s.CodecType == "audio"
		subs = subs || s.CodecType == "subtitle"
	}
	return dur, video, audio, subs
}

func runJob(t *testing.T, spec Spec) (Result, *recSink) {
	t.Helper()
	if spec.OutputDir == "" {
		spec.OutputDir = t.TempDir()
	}
	if spec.Filename == "" {
		spec.Filename = "out"
	}
	if spec.Ext == "" {
		spec.Ext = "mp4"
	}
	sink := &recSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := NewJob("e2e", spec, sink).Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v\nlogs: %s", err, strings.Join(sink.logs, "\n"))
	}
	if left := listDir(t, spec.OutputDir); len(left) != 1 {
		t.Fatalf("output dir holds %v, want just the file", left)
	}
	return res, sink
}

func TestE2EDownloads(t *testing.T) {
	dir := fixtures(t)
	srv := serveFixtures(t, dir)
	cases := []struct {
		name               string
		spec               Spec
		dur                float64
		video, audio, subs bool
	}{
		{"hls ts via redirect", Spec{Kind: core.KindHLS, URL: srv.URL + "/r/ts/index.m3u8"}, 2, true, true, false},
		{"hls fmp4", Spec{Kind: core.KindHLS, URL: srv.URL + "/fmp4/index.m3u8", Ext: "mkv"}, 2, true, true, false},
		{"hls master separate audio capped", Spec{Kind: core.KindHLS, URL: srv.URL + "/r/sep/master.m3u8",
			Quality: core.Quality{MaxHeight: 720}}, 2, true, true, false},
		{"hls explicit tracks", Spec{Kind: core.KindHLS, URL: srv.URL + "/sep/master.m3u8",
			VideoURL: srv.URL + "/r/sep/video/index.m3u8", AudioURL: srv.URL + "/sep/audio/index.m3u8"}, 2, true, true, false},
		// Only the audio is explicit: the video is still auto-picked from the master.
		{"hls explicit audio, auto video", Spec{Kind: core.KindHLS, URL: srv.URL + "/sep/master.m3u8",
			AudioURL: srv.URL + "/sep/audio/index.m3u8", Quality: core.Quality{MaxHeight: 720}}, 2, true, true, false},
		{"hls audio only output", Spec{Kind: core.KindHLS, URL: srv.URL + "/sep/master.m3u8",
			AudioURL: srv.URL + "/sep/audio/index.m3u8", Ext: "m4a"}, 2, false, true, false},
		{"hls embedded subtitles", Spec{Kind: core.KindHLS, URL: srv.URL + "/r/sep/master.m3u8", Ext: "mkv",
			Quality: core.Quality{MaxHeight: 720}, EmbedSubtitles: true}, 2, true, true, true},
		{"dash via redirect", Spec{Kind: core.KindDASH, URL: srv.URL + "/r/dash/manifest.mpd"}, 2, true, true, false},
		{"direct", Spec{Kind: core.KindDirect, URL: srv.URL + "/plain.mp4"}, 2, true, true, false},
		{"direct remux to mkv", Spec{Kind: core.KindDirect, URL: srv.URL + "/plain.mp4", Ext: "mkv", SegmentConcurrency: 1}, 2, true, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			res, sink := runJob(t, c.spec)
			dur, v, a, s := probeStreams(t, res.Path)
			if math.Abs(dur-c.dur) > 0.3 || v != c.video || a != c.audio || s != c.subs {
				t.Fatalf("%s: duration %.2f video=%v audio=%v subs=%v", res.Path, dur, v, a, s)
			}
			if res.Size <= 0 || filepath.Ext(res.Path) != "."+strings.TrimPrefix(orDefault(c.spec.Ext, "mp4"), ".") {
				t.Fatalf("result %+v", res)
			}
			last := sink.last()
			if last.Stage != StageDone || last.Percent != 100 {
				t.Fatalf("final progress %+v", last)
			}
		})
	}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// A playlist joining two fMP4 runs with different init segments (20 fps,
// then 30 fps) must come out with each frame one frame-interval after the
// last: no gap, overlap or speed change at the join.
func TestE2ESplicedFMP4FrameSpacing(t *testing.T) {
	dir := fixtures(t)
	srv := serveFixtures(t, dir)
	res, sink := runJob(t, Spec{Kind: core.KindHLS, URL: srv.URL + "/splice/joined.m3u8"})
	mustContain(t, strings.Join(sink.logs, "\n"), "retime=true")

	dur, v, _ := probeFile(t, res.Path)
	if !v || math.Abs(dur-3) > 0.3 {
		t.Fatalf("duration %.2f video=%v", dur, v)
	}
	out, err := exec.Command(FFprobePath(), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", res.Path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var pts []float64
	for _, l := range strings.Fields(string(out)) {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(l, ","), 64); err == nil {
			pts = append(pts, v)
		}
	}
	sort.Float64s(pts)
	if len(pts) != 40+30 {
		t.Fatalf("%d video packets, want 70", len(pts))
	}
	for i := 1; i < len(pts); i++ {
		want := 1.0 / 20
		if i > 40 {
			want = 1.0 / 30
		}
		if d := pts[i] - pts[i-1]; math.Abs(d-want) > 0.012 {
			t.Fatalf("frame %d: spacing %.4fs, want %.4fs (pts %v)", i, d, want, pts[max(0, i-3):min(len(pts), i+3)])
		}
	}
}

func TestE2EProbeAndThumbnailThroughSOCKS(t *testing.T) {
	dir := fixtures(t)
	srv := serveFixtures(t, dir)
	ss := newSocksServer(t, "u", "p", srv.Listener.Addr().String())
	proxy := ss.url("socks5h")
	url := "http://fixtures.invalid:" + portOf(srv) + "/plain.mp4"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := Probe(ctx, url, core.Headers{Referer: "https://site.test/"}, proxy)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(info.Duration-2) > 0.3 || info.Width != 160 || info.Height != 120 || math.Abs(info.FPS-20) > 0.01 ||
		info.VCodec != "h264" || info.ACodec != "aac" || !strings.Contains(info.Format, "mp4") {
		t.Fatalf("probe %+v", info)
	}
	webp, err := Thumbnail(ctx, ThumbOptions{URL: url, Proxy: proxy, Duration: info.Duration, Width: 96, Seconds: 1, FPS: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(webp) < 12 || string(webp[:4]) != "RIFF" || string(webp[8:12]) != "WEBP" {
		t.Fatalf("not a webp (%d bytes)", len(webp))
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if len(ss.targets) == 0 || !strings.HasPrefix(ss.targets[0], "fixtures.invalid:") {
		t.Fatalf("ffmpeg did not go through the proxy: %v", ss.targets)
	}
}

// With the replace policy nothing is claimed, so a mux that fails must not
// truncate the copy already at the destination.
func TestE2EFailedMuxKeepsReplacedFile(t *testing.T) {
	needFFmpeg(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:1,\ns0.ts\n#EXTINF:1,\ns1.ts\n#EXT-X-ENDLIST\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte(strings.Repeat("not a transport stream ", 400)))
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "keep.mp4")
	if err := os.WriteFile(dest, []byte("the old copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewJob("m", Spec{Kind: core.KindHLS, URL: srv.URL + "/p.m3u8", OutputDir: dir, Filename: "keep", Ext: "mp4",
		Overwrite: core.OverwriteReplace}, nil).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ffmpeg failed") {
		t.Fatalf("err = %v, want an ffmpeg failure", err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "the old copy" {
		t.Fatalf("destination now holds %q", b)
	}
	if left := listDir(t, dir); len(left) != 1 {
		t.Fatalf("left behind %v", left)
	}
}
