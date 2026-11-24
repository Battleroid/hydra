package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// ProbeInfo is what ffprobe reports about a URL or file.
type ProbeInfo struct {
	Duration float64 `json:"duration"`
	Size     int64   `json:"size,omitempty"`
	Format   string  `json:"format"` // ffprobe format_name, e.g. "mov,mp4,m4a,3gp,3g2,mj2"
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	FPS      float64 `json:"fps,omitempty"`
	VCodec   string  `json:"vcodec,omitempty"`
	ACodec   string  `json:"acodec,omitempty"`
	HasVideo bool    `json:"hasVideo"`
	HasAudio bool    `json:"hasAudio"`
}

// Probe reads container metadata with ffprobe. For an MP4 whose moov atom
// sits at the end, ffprobe range-requests the tail rather than the whole file,
// so this costs a few hundred KB at most. A ctx without a deadline gets 30s.
func Probe(ctx context.Context, url string, h core.Headers, proxy string) (*ProbeInfo, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("no URL to probe")
	}
	bin := findFFprobe()
	if bin == "" {
		return nil, errors.New("ffprobe was not found (PATH or HYDRA_FFPROBE)")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}

	args := []string{"-v", "error"}
	if isRemote(url) {
		args = append(args, "-rw_timeout", "15000000")
		args = append(args, ffmpegHeaderArgs(h)...)
		proxyArgs, closeRelay, err := ffmpegProxyArgs(proxy)
		if err != nil {
			return nil, err
		}
		defer closeRelay()
		args = append(args, proxyArgs...)
	}
	args = append(args,
		"-print_format", "json",
		"-show_entries", "format=duration,size,format_name:stream=codec_type,codec_name,width,height,avg_frame_rate,r_frame_rate",
		url,
	)

	cmd := command(ctx, bin, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("probe: %w", ctx.Err())
		}
		msg := firstLine(strings.TrimSpace(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("ffprobe: %s", msg)
	}
	return parseProbe(out)
}

func parseProbe(out []byte) (*ProbeInfo, error) {
	var raw struct {
		Format struct {
			Duration   string `json:"duration"`
			Size       string `json:"size"`
			FormatName string `json:"format_name"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			CodecName    string `json:"codec_name"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
			RFrameRate   string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("unreadable ffprobe output: %w", err)
	}

	res := &ProbeInfo{Format: raw.Format.FormatName}
	res.Duration, _ = strconv.ParseFloat(raw.Format.Duration, 64)
	res.Size, _ = strconv.ParseInt(raw.Format.Size, 10, 64)
	for _, s := range raw.Streams {
		switch s.CodecType {
		case "video":
			// Cover art in an audio file is a one-frame "video" stream; only a
			// stream with real dimensions counts.
			if !res.HasVideo && s.Width > 0 && s.CodecName != "mjpeg" && s.CodecName != "png" {
				res.HasVideo = true
				res.Width, res.Height, res.VCodec = s.Width, s.Height, s.CodecName
				res.FPS = parseRate(s.AvgFrameRate)
				if res.FPS == 0 {
					res.FPS = parseRate(s.RFrameRate)
				}
			}
		case "audio":
			if !res.HasAudio {
				res.HasAudio = true
				res.ACodec = s.CodecName
			}
		}
	}
	return res, nil
}

// parseRate reads "30000/1001", "25/1" or "29.97".
func parseRate(s string) float64 {
	s = strings.TrimSpace(s)
	if n, d, ok := strings.Cut(s, "/"); ok {
		num, err1 := strconv.ParseFloat(n, 64)
		den, err2 := strconv.ParseFloat(d, 64)
		if err1 != nil || err2 != nil || den == 0 {
			return 0
		}
		return num / den
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func isRemote(u string) bool {
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}

// ffmpegHeaderArgs passes the page's request headers to ffmpeg/ffprobe.
func ffmpegHeaderArgs(h core.Headers) []string {
	var args []string
	if h.UserAgent != "" {
		args = append(args, "-user_agent", h.UserAgent)
	}
	if h.Referer != "" {
		args = append(args, "-referer", h.Referer)
	}
	if blk := ffmpegHeaderBlock(h); blk != "" {
		args = append(args, "-headers", blk)
	}
	return args
}

// ffmpegHeaderBlock assembles the CRLF-terminated header lines ffmpeg's -headers
// option expects, for the fields it has no dedicated flag for.
func ffmpegHeaderBlock(h core.Headers) string {
	var b strings.Builder
	add := func(k, v string) {
		if v != "" {
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
			b.WriteString("\r\n")
		}
	}
	add("Origin", h.Origin)
	add("Cookie", h.Cookie)
	add("Authorization", h.Authorization)
	return b.String()
}
