package media

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type subtitleFile struct {
	Path string
	Lang string
	Name string
}

type muxInput struct {
	Video     string
	VideoList bool // Video is a concat-demuxer list of splice runs
	Audio     string
	AudioList bool
	Subtitles []subtitleFile
	Output    string
	// Remux forces a container rewrite even when there is a single input.
	Remux bool
	// RemuxOptional lets a missing ffmpeg fall back to moving the file as is.
	RemuxOptional bool
}

// muxOutput assembles the downloaded elementary streams into the final file.
// When nothing needs combining and the container already matches, the part file
// is simply moved into place.
func muxOutput(j *Job, in muxInput) (string, error) {
	embedSubs := j.spec.EmbedSubtitles && len(in.Subtitles) > 0
	needsFFmpeg := in.Audio != "" || embedSubs || in.Remux || in.VideoList

	ff := findFFmpeg()
	if !ff.Found && in.RemuxOptional && in.Audio == "" && !embedSubs && !in.VideoList {
		j.logf("warn", "ffmpeg not found; saving the file in its original container")
		needsFFmpeg = false
	}
	if !needsFFmpeg {
		if err := moveFile(in.Video, in.Output); err != nil {
			return "", err
		}
		j.writeSidecars(in)
		return in.Output, nil
	}
	if !ff.Found {
		return "", errors.New("ffmpeg is required to combine this stream but was not found (PATH or HYDRA_FFMPEG)")
	}

	// ffmpeg writes into the work folder and the result is moved into place, so
	// a failed or canceled mux never leaves a truncated file at the
	// destination (which, with the replace policy, may hold the old copy).
	tmp := filepath.Join(filepath.Dir(in.Video), "mux"+filepath.Ext(in.Output))
	err := runMux(j, ff, in, tmp, embedSubs)
	if err != nil && embedSubs && !j.canceled() {
		// A malformed caption file should cost the captions, not the video.
		j.logf("warn", "mux with subtitles failed (%v); retrying without them", err)
		err = runMux(j, ff, in, tmp, false)
	}
	if err != nil {
		return "", err
	}
	if err := moveFile(tmp, in.Output); err != nil {
		return "", err
	}
	j.writeSidecars(in)
	return in.Output, nil
}

// runMux runs one ffmpeg -c copy pass from the inputs into out.
func runMux(j *Job, ff ffmpegInfo, in muxInput, out string, embedSubs bool) error {
	outExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(in.Output), "."))
	args := []string{"-hide_banner", "-nostdin", "-y", "-loglevel", "error"}

	type input struct {
		path string
		list bool
	}
	inputs := []input{{in.Video, in.VideoList}}
	if in.Audio != "" {
		inputs = append(inputs, input{in.Audio, in.AudioList})
	}
	if embedSubs {
		for _, s := range in.Subtitles {
			inputs = append(inputs, input{path: s.Path})
		}
	}
	for _, p := range inputs {
		if p.list {
			// A spliced stream: the concat demuxer reads the runs in order and
			// re-bases each one's timestamps onto the end of the previous.
			args = append(args, "-f", "concat", "-safe", "0")
		}
		args = append(args, "-i", p.path)
	}

	if in.Audio != "" {
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	} else {
		// Only picture and sound. "-map 0" would also copy data streams such as
		// the timed-ID3 track many HLS packagers include, which MP4 rejects.
		args = append(args, "-map", "0:v?", "-map", "0:a?")
		if outExt == "mkv" || outExt == "mka" {
			args = append(args, "-map", "0:s?") // Matroska can carry them
		}
	}
	if embedSubs {
		base := 1
		if in.Audio != "" {
			base = 2
		}
		for i := range in.Subtitles {
			args = append(args, "-map", strconv.Itoa(base+i))
		}
	}

	args = append(args, "-c", "copy")
	if embedSubs {
		switch outExt {
		case "mp4", "m4v", "mov":
			args = append(args, "-c:s", "mov_text")
		default:
			args = append(args, "-c:s", "webvtt")
		}
		for i, s := range in.Subtitles {
			if s.Lang != "" {
				args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "language="+normalizeLang(s.Lang))
			}
			if s.Name != "" {
				args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "title="+s.Name)
			}
		}
	}

	if j.spec.Title != "" {
		args = append(args, "-metadata", "title="+j.spec.Title)
	}
	switch outExt {
	case "mp4", "m4v", "mov", "m4a":
		args = append(args, "-movflags", "+faststart")
	}

	args = append(args, "-progress", "pipe:1", out)
	j.logf("debug", "ffmpeg %s", strings.Join(args, " "))

	cmd := command(j.ctx, ff.Path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting ffmpeg: %w", err)
	}

	j.pctOverride.Store(0)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		trackFFmpegProgress(j, stdout)
	}()
	<-progressDone // stdout closes when ffmpeg exits; Wait must come after the reads
	err = cmd.Wait()

	if err != nil {
		j.pctOverride.Store(-1)
		_ = os.Remove(out)
		if j.canceled() {
			return ErrCanceled
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 800 {
			msg = truncateUTF8(msg, 800) + "…"
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("ffmpeg failed: %s", msg)
	}
	return nil
}

// writeSidecars moves subtitles that were not embedded next to the output.
func (j *Job) writeSidecars(in muxInput) {
	if j.spec.EmbedSubtitles {
		return
	}
	for _, s := range in.Subtitles {
		dest := strings.TrimSuffix(in.Output, filepath.Ext(in.Output))
		if s.Lang != "" {
			dest += "." + SanitizeName(s.Lang)
		}
		dest += ".vtt"
		if err := moveFile(s.Path, dest); err != nil {
			j.logf("warn", "subtitle %q not saved: %v", s.Lang, err)
		}
	}
}

// remuxToTS copies one fMP4 splice into MPEG-TS without re-encoding, moving its
// timestamps onto TS's fixed 90 kHz clock so it can be joined with parts that
// were timed differently.
func remuxToTS(j *Job, in, out string) error {
	ff := findFFmpeg()
	if !ff.Found {
		return errors.New("ffmpeg is required to join splices that use different timing")
	}
	cmd := command(j.ctx, ff.Path,
		"-hide_banner", "-nostdin", "-y", "-loglevel", "error",
		"-i", in, "-map", "0:v?", "-map", "0:a?", "-c", "copy", "-f", "mpegts", out)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if j.canceled() {
			return ErrCanceled
		}
		msg := firstLine(strings.TrimSpace(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("could not re-time a splice: %s", msg)
	}
	return nil
}

// trackFFmpegProgress converts ffmpeg's -progress stream into a percentage.
func trackFFmpegProgress(j *Job, r io.Reader) {
	total := float64(j.muxDuration.Load()) / 1000
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok || (key != "out_time_us" && key != "out_time_ms") {
			continue
		}
		micros, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || total <= 0 {
			continue
		}
		// out_time_ms is misnamed upstream: both fields are microseconds.
		pct := micros / 1e6 / total * 100
		pct = max(0, min(pct, 100))
		j.pctOverride.Store(int64(pct * 100))
	}
	_, _ = io.Copy(io.Discard, r)
}

func normalizeLang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if i := strings.IndexAny(l, "-_"); i > 0 {
		l = l[:i]
	}
	// ffmpeg prefers ISO 639-2 but tolerates two-letter codes.
	return l
}

// moveFile renames when possible and falls back to copy for cross-volume moves.
func moveFile(src, dst string) error {
	if src == dst {
		return nil
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = in.Close()
	return os.Remove(src)
}
