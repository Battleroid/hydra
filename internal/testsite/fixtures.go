package testsite

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// fixtureVersion names the shared cache directory; bump it when the
// generated media changes so stale caches from older binaries are ignored.
const fixtureVersion = "v1"

var (
	fixOnce sync.Once
	fixDir  string
	fixErr  error
)

// fixtures generates the media files once per test binary, caching them in
// the OS temp dir so parallel package binaries share one copy. Generation
// happens in a private directory that is renamed into place, so a reader
// never sees a half-written cache.
func fixtures() (string, error) {
	fixOnce.Do(func() {
		fixDir = filepath.Join(os.TempDir(), "hls-hydra-testsite-"+fixtureVersion)
		if _, err := os.Stat(filepath.Join(fixDir, "done")); err == nil {
			return
		}
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			fixErr = fmt.Errorf("ffmpeg not found: %w", err)
			return
		}
		tmp, err := os.MkdirTemp(os.TempDir(), "hls-hydra-testsite-gen-")
		if err != nil {
			fixErr = err
			return
		}
		if err := generate(tmp); err != nil {
			_ = os.RemoveAll(tmp)
			fixErr = err
			return
		}
		if err := os.Rename(tmp, fixDir); err != nil {
			// Another binary won the race; use its copy.
			_ = os.RemoveAll(tmp)
			if _, serr := os.Stat(filepath.Join(fixDir, "done")); serr != nil {
				fixErr = err
			}
		}
	})
	return fixDir, fixErr
}

// video source with noise so the encodes are big enough to pass the size
// rules (a clean testsrc compresses to almost nothing).
func lavfiVideo(w, h int) string {
	return fmt.Sprintf("testsrc=size=%dx%d:rate=30,noise=alls=25:allf=t", w, h)
}

func ffmpeg(dir string, args ...string) error {
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %v: %w: %s", args, err, stderr.String())
	}
	return nil
}

func generate(dir string) error {
	x264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30"}
	mp4 := func(out string, w, h int) error {
		args := []string{"-f", "lavfi", "-i", lavfiVideo(w, h), "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100", "-t", "3"}
		args = append(args, x264...)
		args = append(args, "-c:a", "aac", "-movflags", "+faststart", out)
		return ffmpeg(dir, args...)
	}
	if err := mp4("full.mp4", 640, 360); err != nil {
		return err
	}
	if err := mp4("small.mp4", 320, 180); err != nil {
		return err
	}
	full, err := os.ReadFile(filepath.Join(dir, "full.mp4"))
	if err != nil {
		return err
	}
	// tiny.mp4: a real ftyp header but only 100 KB, like a preview sprite.
	if err := os.WriteFile(filepath.Join(dir, "tiny.mp4"), full[:100<<10], 0o644); err != nil {
		return err
	}

	hlsVideo := func(sub string, w, h int) error {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return err
		}
		args := []string{"-f", "lavfi", "-i", lavfiVideo(w, h), "-t", "3", "-an"}
		args = append(args, x264...)
		args = append(args, "-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod",
			"-hls_segment_filename", sub+"/seg%d.ts", sub+"/index.m3u8")
		return ffmpeg(dir, args...)
	}
	for _, v := range []struct {
		sub  string
		w, h int
	}{{"hls/v360", 640, 360}, {"hls/v720", 1280, 720}, {"ads/v180", 320, 180}} {
		if err := hlsVideo(v.sub, v.w, v.h); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "hls/aud"), 0o755); err != nil {
		return err
	}
	if err := ffmpeg(dir, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100", "-t", "3", "-vn",
		"-c:a", "aac", "-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod",
		"-hls_segment_filename", "hls/aud/seg%d.ts", "hls/aud/index.m3u8"); err != nil {
		return err
	}
	master := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="aud/index.m3u8"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS="avc1.42c01e,mp4a.40.2",AUDIO="aud"` + "\nv360/index.m3u8\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=2800000,RESOLUTION=1280x720,FRAME-RATE=30.000,CODECS="avc1.42c01f,mp4a.40.2",AUDIO="aud"` + "\nv720/index.m3u8\n"
	if err := os.WriteFile(filepath.Join(dir, "hls/master.m3u8"), []byte(master), 0o644); err != nil {
		return err
	}
	ad := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=300000,RESOLUTION=320x180,CODECS="avc1.42c00d"` + "\nv180/index.m3u8\n"
	if err := os.WriteFile(filepath.Join(dir, "ads/master.m3u8"), []byte(ad), 0o644); err != nil {
		return err
	}

	var jpg bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := range 36 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 7), 128, 255})
		}
	}
	if err := jpeg.Encode(&jpg, img, nil); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "thumb.jpg"), jpg.Bytes(), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "done"), []byte(fixtureVersion), 0o644)
}
