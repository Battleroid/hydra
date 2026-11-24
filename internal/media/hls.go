package media

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

/* ------------------------------------------------------------------ */
/* playlist model                                                      */
/* ------------------------------------------------------------------ */

type hlsKey struct {
	Method    string
	URI       string
	IV        []byte
	KeyFormat string
}

type hlsSegment struct {
	URL       string
	ByteRange string // "bytes=start-end"
	Key       *hlsKey
	Seq       uint64
	Duration  float64

	// Splice bookkeeping. Server-side ad insertion stitches separately encoded
	// material into one playlist: EXT-X-DISCONTINUITY marks each join, and in
	// fMP4 each part can bring its own EXT-X-MAP init segment. Segments are
	// assembled per run (same Disc and Init), then the runs are joined.
	Disc  int         // discontinuity sequence this segment belongs to
	Init  *hlsSegment // the EXT-X-MAP in force for this segment (fMP4)
	Ad    bool        // inside an EXT-X-CUE-OUT … CUE-IN break
	Start float64     // position on the playlist timeline, seconds

	// The segment's place in the job's piece map (nil: not shown, such as
	// an init segment).
	pt *pieceTrack
	pi int
}

type hlsRendition struct {
	Type      string // AUDIO | SUBTITLES
	Group     string
	Name      string
	Lang      string
	URI       string
	Channels  int
	IsDefault bool
	Forced    bool
}

type hlsVariant struct {
	URL           string
	Bandwidth     int // AVERAGE-BANDWIDTH when given, else BANDWIDTH
	PeakBandwidth int // BANDWIDTH
	Width, Height int
	FPS           float64
	Codecs        string
	AudioGroup    string
	SubGroup      string
}

type hlsPlaylist struct {
	Segments []hlsSegment
	Init     *hlsSegment
	Duration float64
	IsLive   bool
	IsMaster bool

	// Master playlists: every variant and rendition declared.
	Variants        []hlsVariant
	AudioRenditions map[string][]hlsRendition
	SubRenditions   map[string][]hlsRendition
	SessionKeys     []hlsKey

	// Number of CUE-OUT ad breaks marked in this playlist.
	AdBreaks int
}

func resolveRef(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

// parseHLSAttrs handles ATTR=value and ATTR="quoted,value" lists.
func parseHLSAttrs(s string) map[string]string {
	out := map[string]string{}
	i := 0
	for i < len(s) {
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		var val string
		if i < len(s) && s[i] == '"' {
			end := strings.IndexByte(s[i+1:], '"')
			if end < 0 {
				val = s[i+1:]
				i = len(s)
			} else {
				val = s[i+1 : i+1+end]
				i += end + 2
				if i < len(s) && s[i] == ',' {
					i++
				}
			}
		} else {
			end := strings.IndexByte(s[i:], ',')
			if end < 0 {
				val = strings.TrimSpace(s[i:])
				i = len(s)
			} else {
				val = strings.TrimSpace(s[i : i+end])
				i += end + 1
			}
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func parseByteRange(spec string, prevEnd int64) (rangeHeader string, end int64, ok bool) {
	// "length[@offset]"
	parts := strings.SplitN(strings.TrimSpace(spec), "@", 2)
	length, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || length <= 0 {
		return "", prevEnd, false
	}
	offset := prevEnd
	if len(parts) == 2 {
		if o, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
			offset = o
		}
	}
	return fmt.Sprintf("bytes=%d-%d", offset, offset+length-1), offset + length, true
}

func parseResolution(s string) (int, int) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	if !ok {
		return 0, 0
	}
	wi, _ := strconv.Atoi(w)
	hi, _ := strconv.Atoi(h)
	return wi, hi
}

func parseKey(attrs map[string]string, base string) *hlsKey {
	method := attrs["METHOD"]
	if method == "" || method == "NONE" {
		return nil
	}
	k := &hlsKey{Method: method, KeyFormat: attrs["KEYFORMAT"]}
	if uri := attrs["URI"]; uri != "" {
		k.URI = resolveRef(base, uri)
	}
	if ivs := attrs["IV"]; ivs != "" {
		ivs = strings.TrimPrefix(strings.TrimPrefix(ivs, "0x"), "0X")
		if raw, err := hex.DecodeString(ivs); err == nil && len(raw) == 16 {
			k.IV = raw
		}
	}
	return k
}

// isDRMKey reports whether a key is a DRM scheme rather than plain AES-128:
// any SAMPLE-AES variant, or a key format other than the clear "identity".
func isDRMKey(k *hlsKey) bool {
	if k == nil {
		return false
	}
	m := strings.ToUpper(k.Method)
	if strings.HasPrefix(m, "SAMPLE-AES") || m == "ISO-23001-7" {
		return true
	}
	return k.KeyFormat != "" && !strings.EqualFold(k.KeyFormat, "identity")
}

func parseHLSPlaylist(text, base string) (*hlsPlaylist, error) {
	text = strings.TrimPrefix(text, bom)
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "#EXTM3U") {
		return nil, errors.New("not an M3U8 playlist")
	}

	pl := &hlsPlaylist{
		IsLive:          true,
		AudioRenditions: map[string][]hlsRendition{},
		SubRenditions:   map[string][]hlsRendition{},
	}
	var curKey *hlsKey
	var seq uint64
	var pendingRange string
	var prevEnd int64
	var pendingDur float64

	disc := 0               // discontinuity sequence of the next segment
	var curInit *hlsSegment // EXT-X-MAP in force
	inAd := false           // between CUE-OUT and CUE-IN
	adLeft := 0.0           // declared break length still to run, if given

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			typ := attrs["TYPE"]
			if typ != "AUDIO" && typ != "SUBTITLES" {
				continue
			}
			ch, _ := strconv.Atoi(strings.SplitN(attrs["CHANNELS"], "/", 2)[0])
			group := attrs["GROUP-ID"]
			r := hlsRendition{
				Type:      typ,
				Group:     group,
				Name:      attrs["NAME"],
				Lang:      attrs["LANGUAGE"],
				Channels:  ch,
				IsDefault: attrs["DEFAULT"] == "YES",
				Forced:    attrs["FORCED"] == "YES",
			}
			if uri := attrs["URI"]; uri != "" {
				r.URI = resolveRef(base, uri)
			}
			if typ == "AUDIO" {
				pl.AudioRenditions[group] = append(pl.AudioRenditions[group], r)
			} else {
				pl.SubRenditions[group] = append(pl.SubRenditions[group], r)
			}
			continue
		}

		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			pl.IsMaster = true
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			j := i + 1
			for j < len(lines) && (strings.TrimSpace(lines[j]) == "" || strings.HasPrefix(strings.TrimSpace(lines[j]), "#")) {
				j++
			}
			if j < len(lines) {
				peak, _ := strconv.Atoi(attrs["BANDWIDTH"])
				bw := peak
				if avg, err := strconv.Atoi(attrs["AVERAGE-BANDWIDTH"]); err == nil && avg > 0 {
					bw = avg
				}
				w, h := parseResolution(attrs["RESOLUTION"])
				fps, _ := strconv.ParseFloat(attrs["FRAME-RATE"], 64)
				pl.Variants = append(pl.Variants, hlsVariant{
					URL:           resolveRef(base, strings.TrimSpace(lines[j])),
					Bandwidth:     bw,
					PeakBandwidth: peak,
					Width:         w,
					Height:        h,
					FPS:           fps,
					Codecs:        attrs["CODECS"],
					AudioGroup:    attrs["AUDIO"],
					SubGroup:      attrs["SUBTITLES"],
				})
			}
			i = j
			continue
		}

		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			if v, err := strconv.ParseUint(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64); err == nil {
				seq = v
			}
		case strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			if k := parseKey(parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-SESSION-KEY:")), base); k != nil {
				pl.SessionKeys = append(pl.SessionKeys, *k)
			}
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			k := parseKey(parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:")), base)
			// Several KEY tags in a row offer alternatives (identity plus DRM
			// formats); a clear AES-128 key wins over the DRM ones.
			if k != nil && curKey != nil && isDRMKey(k) && !isDRMKey(curKey) && keyRun(lines, i) {
				break
			}
			curKey = k
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if uri := attrs["URI"]; uri != "" {
				init := &hlsSegment{URL: resolveRef(base, uri), Key: curKey}
				if br := attrs["BYTERANGE"]; br != "" {
					if rh, _, ok := parseByteRange(br, 0); ok {
						init.ByteRange = rh
					}
				}
				// Each segment remembers the map in force; spliced fMP4 changes
				// it mid-playlist, and keeping only one breaks every other part.
				curInit = init
				if pl.Init == nil {
					pl.Init = init
				}
			}
		case strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			if v, err := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:")); err == nil {
				disc = v
			}
		case line == "#EXT-X-DISCONTINUITY":
			disc++
		case strings.HasPrefix(line, "#EXT-X-CUE-OUT-CONT"):
			if !inAd { // playlist window opened mid-break
				inAd = true
				pl.AdBreaks++
			}
		case strings.HasPrefix(line, "#EXT-X-CUE-OUT"):
			if !inAd {
				pl.AdBreaks++
			}
			inAd = true
			adLeft = parseCueDuration(strings.TrimPrefix(line, "#EXT-X-CUE-OUT"))
		case strings.HasPrefix(line, "#EXT-X-CUE-IN"):
			inAd = false
			adLeft = 0
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
		case strings.HasPrefix(line, "#EXTINF:"):
			v := strings.SplitN(strings.TrimPrefix(line, "#EXTINF:"), ",", 2)[0]
			pendingDur, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
		case line == "#EXT-X-ENDLIST":
			pl.IsLive = false
		case strings.HasPrefix(line, "#"):
			// other tags are not needed for downloading
		default:
			seg := hlsSegment{
				URL:      resolveRef(base, line),
				Key:      curKey,
				Seq:      seq,
				Duration: pendingDur,
				Disc:     disc,
				Init:     curInit,
				Ad:       inAd,
				Start:    pl.Duration,
			}
			// A CUE-OUT that declares its length ends by itself even if the
			// playlist never sends CUE-IN.
			if inAd && adLeft > 0 {
				adLeft -= pendingDur
				if adLeft <= 0.05 {
					inAd = false
					adLeft = 0
				}
			}
			if pendingRange != "" {
				if rh, end, ok := parseByteRange(pendingRange, prevEnd); ok {
					seg.ByteRange = rh
					prevEnd = end
				}
				pendingRange = ""
			} else {
				prevEnd = 0
			}
			pl.Segments = append(pl.Segments, seg)
			pl.Duration += pendingDur
			pendingDur = 0
			seq++
		}
	}

	// An audio-only master declares renditions and no EXT-X-STREAM-INF, so it
	// never trips the check above, but it is still a master, not a broken
	// media playlist.
	if len(pl.Segments) == 0 && len(pl.AudioRenditions) > 0 {
		pl.IsMaster = true
	}
	if pl.IsMaster && len(pl.Segments) == 0 {
		return pl, nil
	}
	if len(pl.Segments) == 0 {
		return nil, errors.New("playlist contains no segments")
	}
	return pl, nil
}

// keyRun reports whether the KEY tag at line i directly follows another KEY
// tag (alternatives for the same segments).
func keyRun(lines []string, i int) bool {
	for k := i - 1; k >= 0; k-- {
		l := strings.TrimSpace(lines[k])
		if l == "" {
			continue
		}
		return strings.HasPrefix(l, "#EXT-X-KEY:")
	}
	return false
}

// drmMethod returns the DRM key method used anywhere in the playlist, or "".
func (pl *hlsPlaylist) drmMethod() string {
	for i := range pl.SessionKeys {
		if isDRMKey(&pl.SessionKeys[i]) {
			return pl.SessionKeys[i].Method
		}
	}
	for _, s := range pl.Segments {
		if isDRMKey(s.Key) {
			return s.Key.Method
		}
	}
	return ""
}

/* ------------------------------------------------------------------ */
/* ad breaks                                                           */
/* ------------------------------------------------------------------ */

// timeRange is a half-open [start, end) span on a playlist's timeline.
type timeRange struct{ start, end float64 }

// parseCueDuration reads "8.0" or "DURATION=8.0" after EXT-X-CUE-OUT.
func parseCueDuration(rest string) float64 {
	rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
	if rest == "" {
		return 0
	}
	if strings.Contains(rest, "=") {
		a := parseHLSAttrs(rest)
		if v, err := strconv.ParseFloat(a["DURATION"], 64); err == nil {
			return v
		}
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(strings.SplitN(rest, ",", 2)[0]), 64)
	return v
}

// adRanges merges a playlist's marked ad segments into time spans.
func adRanges(pl *hlsPlaylist) []timeRange {
	var out []timeRange
	for _, s := range pl.Segments {
		if !s.Ad {
			continue
		}
		end := s.Start + s.Duration
		if n := len(out); n > 0 && s.Start-out[n-1].end < 0.05 {
			out[n-1].end = end
		} else {
			out = append(out, timeRange{s.Start, end})
		}
	}
	return out
}

func inRanges(t float64, rs []timeRange) bool {
	for _, r := range rs {
		if t >= r.start && t < r.end {
			return true
		}
	}
	return false
}

// hlsTrack is one assembled track, ready for the final mux: either a single
// file, or several splice runs listed for ffmpeg's concat demuxer (which
// re-bases each run's timestamps onto the end of the previous one).
type hlsTrack struct {
	Path      string
	List      bool // Path is a concat list, not a media file
	AdBreaks  int
	AdSeconds float64
}

// selectSegments drops segments whose midpoint falls in a skipped span. The
// spans come from both tracks' markers, so video and audio lose exactly the
// same stretch even when only one playlist carries the CUE tags.
func selectSegments(pl *hlsPlaylist, drop []timeRange) ([]hlsSegment, *hlsTrack) {
	tr := &hlsTrack{}
	if len(drop) == 0 {
		return pl.Segments, tr
	}
	out := make([]hlsSegment, 0, len(pl.Segments))
	last := -1.0
	for _, s := range pl.Segments {
		if inRanges(s.Start+s.Duration/2, drop) {
			tr.AdSeconds += s.Duration
			if last < 0 || s.Start-last > 0.05 {
				tr.AdBreaks++
			}
			last = s.Start + s.Duration
			continue
		}
		out = append(out, s)
	}
	return out, tr
}

func sameInit(a, b *hlsSegment) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL && a.ByteRange == b.ByteRange
}

// splitRuns cuts the segment list wherever a discontinuity or a new init
// segment begins. Bytes cannot simply be appended across such a join: fMP4
// fragments are only readable with their own init, and timestamps restart.
func splitRuns(segs []hlsSegment) [][]hlsSegment {
	var runs [][]hlsSegment
	for i, s := range segs {
		if i == 0 || s.Disc != segs[i-1].Disc || !sameInit(s.Init, segs[i-1].Init) {
			runs = append(runs, nil)
		}
		runs[len(runs)-1] = append(runs[len(runs)-1], s)
	}
	return runs
}

// distinctInits counts the different fMP4 init segments across the runs.
func distinctInits(runs [][]hlsSegment) int {
	seen := map[string]bool{}
	for _, r := range runs {
		if in := r[0].Init; in != nil {
			seen[in.URL+"|"+in.ByteRange] = true
		}
	}
	return len(seen)
}
