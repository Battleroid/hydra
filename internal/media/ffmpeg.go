package media

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ffmpegInfo describes the ffmpeg binary found on this machine.
type ffmpegInfo struct {
	Found   bool
	Path    string
	Version string
}

var (
	ffmpegOnce   sync.Once
	ffmpegCached ffmpegInfo
	ffprobeOnce  sync.Once
	ffprobeFound string
)

// findFFmpeg locates ffmpeg once (HYDRA_FFMPEG, else PATH) and caches it.
func findFFmpeg() ffmpegInfo {
	ffmpegOnce.Do(func() { ffmpegCached = discoverFFmpeg() })
	return ffmpegCached
}

func discoverFFmpeg() ffmpegInfo {
	path := lookTool("HYDRA_FFMPEG", "ffmpeg")
	if path == "" {
		return ffmpegInfo{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := command(ctx, path, "-version").Output()
	if err != nil {
		return ffmpegInfo{}
	}
	version := ""
	if line := strings.SplitN(string(out), "\n", 2)[0]; line != "" {
		if fields := strings.Fields(line); len(fields) >= 3 {
			version = fields[2]
		}
	}
	return ffmpegInfo{Found: true, Path: path, Version: version}
}

// findFFprobe locates ffprobe once (HYDRA_FFPROBE, else PATH).
func findFFprobe() string {
	ffprobeOnce.Do(func() { ffprobeFound = lookTool("HYDRA_FFPROBE", "ffprobe") })
	return ffprobeFound
}

func lookTool(env, name string) string {
	if p := strings.TrimSpace(os.Getenv(env)); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if lp, err := exec.LookPath(p); err == nil {
			return lp
		}
		return ""
	}
	if lp, err := exec.LookPath(name); err == nil {
		return lp
	}
	return ""
}

// FFmpegVersion is the version string of the ffmpeg in use, or "" if none.
func FFmpegVersion() string { return findFFmpeg().Version }

// FFmpegPath is the ffmpeg binary in use, or "" if none was found.
func FFmpegPath() string { return findFFmpeg().Path }

// FFprobePath is the ffprobe binary in use, or "" if none was found.
func FFprobePath() string { return findFFprobe() }

// command builds a child process that is killed with ctx and whose pipes are
// abandoned shortly after, so a stuck grandchild cannot hang Wait.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = truncateUTF8(s, 300) + "…"
	}
	return s
}
