package media

import (
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

/* ------------------------------------------------------------------ */
/* MPD model                                                           */
/* ------------------------------------------------------------------ */

type mpdDoc struct {
	XMLName                   xml.Name    `xml:"MPD"`
	Type                      string      `xml:"type,attr"`
	MediaPresentationDuration string      `xml:"mediaPresentationDuration,attr"`
	BaseURL                   []string    `xml:"BaseURL"`
	Periods                   []mpdPeriod `xml:"Period"`
}

type mpdPeriod struct {
	ID             string          `xml:"id,attr"`
	Duration       string          `xml:"duration,attr"`
	BaseURL        []string        `xml:"BaseURL"`
	AdaptationSets []adaptationSet `xml:"AdaptationSet"`
}

type descriptor struct {
	SchemeIDURI string `xml:"schemeIdUri,attr"`
	Value       string `xml:"value,attr"`
}

type adaptationSet struct {
	ID                string           `xml:"id,attr"`
	MimeType          string           `xml:"mimeType,attr"`
	ContentType       string           `xml:"contentType,attr"`
	Lang              string           `xml:"lang,attr"`
	Codecs            string           `xml:"codecs,attr"`
	Width             int              `xml:"width,attr"`
	Height            int              `xml:"height,attr"`
	FrameRate         string           `xml:"frameRate,attr"`
	BaseURL           []string         `xml:"BaseURL"`
	SegmentTemplate   *segmentTemplate `xml:"SegmentTemplate"`
	SegmentList       *segmentList     `xml:"SegmentList"`
	SegmentBase       *segmentBase     `xml:"SegmentBase"`
	ContentProtection []descriptor     `xml:"ContentProtection"`
	Roles             []descriptor     `xml:"Role"`
	AudioChannels     []descriptor     `xml:"AudioChannelConfiguration"`
	Representations   []representation `xml:"Representation"`
}

type representation struct {
	ID                string           `xml:"id,attr"`
	Bandwidth         int              `xml:"bandwidth,attr"`
	Width             int              `xml:"width,attr"`
	Height            int              `xml:"height,attr"`
	FrameRate         string           `xml:"frameRate,attr"`
	Codecs            string           `xml:"codecs,attr"`
	MimeType          string           `xml:"mimeType,attr"`
	BaseURL           []string         `xml:"BaseURL"`
	SegmentTemplate   *segmentTemplate `xml:"SegmentTemplate"`
	SegmentList       *segmentList     `xml:"SegmentList"`
	SegmentBase       *segmentBase     `xml:"SegmentBase"`
	ContentProtection []descriptor     `xml:"ContentProtection"`
	AudioChannels     []descriptor     `xml:"AudioChannelConfiguration"`
}

type segmentTemplate struct {
	Media          string           `xml:"media,attr"`
	Initialization string           `xml:"initialization,attr"`
	StartNumber    *int64           `xml:"startNumber,attr"`
	Timescale      int64            `xml:"timescale,attr"`
	Duration       int64            `xml:"duration,attr"`
	Timeline       *segmentTimeline `xml:"SegmentTimeline"`
}

type segmentTimeline struct {
	S []timelineEntry `xml:"S"`
}

type timelineEntry struct {
	T *int64 `xml:"t,attr"`
	D int64  `xml:"d,attr"`
	R int64  `xml:"r,attr"`
}

type segmentList struct {
	Timescale      int64           `xml:"timescale,attr"`
	Duration       int64           `xml:"duration,attr"`
	Initialization *initialization `xml:"Initialization"`
	SegmentURLs    []segmentURLRef `xml:"SegmentURL"`
}

type initialization struct {
	SourceURL string `xml:"sourceURL,attr"`
	Range     string `xml:"range,attr"`
}

type segmentURLRef struct {
	Media      string `xml:"media,attr"`
	MediaRange string `xml:"mediaRange,attr"`
}

type segmentBase struct {
	IndexRange     string          `xml:"indexRange,attr"`
	Initialization *initialization `xml:"Initialization"`
}

func parseMPD(raw []byte) (*mpdDoc, error) {
	var doc mpdDoc
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	return &doc, nil
}

/* ------------------------------------------------------------------ */
/* helpers                                                             */
/* ------------------------------------------------------------------ */

var isoDurationRe = regexp.MustCompile(
	`^P(?:([\d.]+)Y)?(?:([\d.]+)M)?(?:([\d.]+)D)?(?:T(?:([\d.]+)H)?(?:([\d.]+)M)?(?:([\d.]+)S)?)?$`)

func parseISODuration(s string) float64 {
	m := isoDurationRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	num := func(i int) float64 {
		if m[i] == "" {
			return 0
		}
		v, _ := strconv.ParseFloat(m[i], 64)
		return v
	}
	return num(1)*31536000 + num(2)*2592000 + num(3)*86400 +
		num(4)*3600 + num(5)*60 + num(6)
}

// joinBase applies a chain of BaseURL elements to the manifest location.
func joinBase(base string, levels ...[]string) string {
	out := base
	for _, level := range levels {
		for _, b := range level {
			b = strings.TrimSpace(b)
			if b != "" {
				out = resolveRef(out, b)
			}
		}
	}
	return out
}

var templateVarRe = regexp.MustCompile(`\$(RepresentationID|Number|Bandwidth|Time|SubNumber)(%0\d+[du])?\$`)

func expandDashTemplate(tpl, repID string, bandwidth int, number, timeVal int64) string {
	out := strings.ReplaceAll(tpl, "$$", "\x00")
	out = templateVarRe.ReplaceAllStringFunc(out, func(match string) string {
		parts := templateVarRe.FindStringSubmatch(match)
		name, format := parts[1], parts[2]
		format = strings.Replace(format, "u", "d", 1)
		var v int64
		switch name {
		case "RepresentationID":
			return repID
		case "Bandwidth":
			v = int64(bandwidth)
		case "Number", "SubNumber":
			v = number
		case "Time":
			v = timeVal
		}
		if format != "" {
			return fmt.Sprintf(format, v)
		}
		return strconv.FormatInt(v, 10)
	})
	return strings.ReplaceAll(out, "\x00", "$")
}

func rangeHeader(spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ""
	}
	if strings.HasPrefix(spec, "bytes=") {
		return spec
	}
	return "bytes=" + spec
}

// channelsOf reads AudioChannelConfiguration (plain count, or the Dolby
// hex mask, where it counts bits).
func channelsOf(ds []descriptor) int {
	for _, d := range ds {
		v := strings.TrimSpace(d.Value)
		if strings.Contains(d.SchemeIDURI, "dolby") {
			if mask, err := strconv.ParseUint(v, 16, 32); err == nil {
				n := 0
				for ; mask != 0; mask &= mask - 1 {
					n++
				}
				return n
			}
		}
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 0
}

/* ------------------------------------------------------------------ */
/* segment construction                                                */
/* ------------------------------------------------------------------ */

type dashTrack struct {
	Init     *hlsSegment
	Segments []hlsSegment
	Rep      representation
	Set      adaptationSet
	Duration float64
}

func buildDashTrack(base string, period mpdPeriod, set adaptationSet, rep representation, periodDuration float64) (*dashTrack, error) {
	repBase := joinBase(base, period.BaseURL, set.BaseURL, rep.BaseURL)

	tpl := rep.SegmentTemplate
	if tpl == nil {
		tpl = set.SegmentTemplate
	}
	list := rep.SegmentList
	if list == nil {
		list = set.SegmentList
	}
	sbase := rep.SegmentBase
	if sbase == nil {
		sbase = set.SegmentBase
	}

	track := &dashTrack{Rep: rep, Set: set, Duration: periodDuration}

	switch {
	case tpl != nil && tpl.Media != "":
		if tpl.Initialization != "" {
			track.Init = &hlsSegment{
				URL: resolveRef(repBase,
					expandDashTemplate(tpl.Initialization, rep.ID, rep.Bandwidth, 0, 0)),
			}
		}
		timescale := tpl.Timescale
		if timescale <= 0 {
			timescale = 1
		}
		startNumber := int64(1)
		if tpl.StartNumber != nil {
			startNumber = *tpl.StartNumber
		}

		if tpl.Timeline != nil && len(tpl.Timeline.S) > 0 {
			number := startNumber
			var current int64
			for _, s := range tpl.Timeline.S {
				if s.T != nil {
					current = *s.T
				}
				repeat := s.R
				if repeat < 0 {
					// Negative r means "until the end of the period".
					if periodDuration > 0 && s.D > 0 {
						remaining := int64(periodDuration*float64(timescale)) - current
						repeat = remaining/s.D - 1
						if repeat < 0 {
							repeat = 0
						}
					} else {
						repeat = 0
					}
				}
				for i := int64(0); i <= repeat; i++ {
					track.Segments = append(track.Segments, hlsSegment{
						URL: resolveRef(repBase,
							expandDashTemplate(tpl.Media, rep.ID, rep.Bandwidth, number, current)),
						Duration: float64(s.D) / float64(timescale),
					})
					current += s.D
					number++
				}
			}
		} else {
			if tpl.Duration <= 0 {
				return nil, errors.New("SegmentTemplate has neither a timeline nor a duration")
			}
			segDur := float64(tpl.Duration) / float64(timescale)
			if periodDuration <= 0 {
				return nil, errors.New("cannot determine how many segments this stream has (no period duration)")
			}
			count := int64(math.Ceil(periodDuration/segDur - 1e-6))
			for i := int64(0); i < count; i++ {
				number := startNumber + i
				timeVal := i * tpl.Duration
				track.Segments = append(track.Segments, hlsSegment{
					URL: resolveRef(repBase,
						expandDashTemplate(tpl.Media, rep.ID, rep.Bandwidth, number, timeVal)),
					Duration: segDur,
				})
			}
		}

	case list != nil && len(list.SegmentURLs) > 0:
		if list.Initialization != nil && (list.Initialization.SourceURL != "" || list.Initialization.Range != "") {
			src := list.Initialization.SourceURL
			track.Init = &hlsSegment{
				URL:       resolveRef(repBase, src),
				ByteRange: rangeHeader(list.Initialization.Range),
			}
		}
		for _, s := range list.SegmentURLs {
			track.Segments = append(track.Segments, hlsSegment{
				URL:       resolveRef(repBase, s.Media),
				ByteRange: rangeHeader(s.MediaRange),
			})
		}

	case sbase != nil || len(rep.BaseURL) > 0:
		// Single-file representation: the BaseURL is the media.
		track.Segments = append(track.Segments, hlsSegment{URL: repBase})

	default:
		return nil, fmt.Errorf("representation %q uses an unsupported segment addressing mode", rep.ID)
	}

	if len(track.Segments) == 0 {
		return nil, fmt.Errorf("representation %q produced no segments", rep.ID)
	}
	return track, nil
}

/* ------------------------------------------------------------------ */
/* selection                                                           */
/* ------------------------------------------------------------------ */

func dashKind(set adaptationSet, rep representation) string {
	mime := strings.ToLower(rep.MimeType)
	if mime == "" {
		mime = strings.ToLower(set.MimeType)
	}
	if mime == "" {
		mime = strings.ToLower(set.ContentType)
	}
	switch {
	case strings.Contains(mime, "video"):
		return "video"
	case strings.Contains(mime, "audio"):
		return "audio"
	case strings.Contains(mime, "text") || strings.Contains(mime, "ttml") || strings.Contains(mime, "vtt"):
		return "subtitle"
	case strings.Contains(mime, "image"):
		return "image" // thumbnail tiles
	}
	codecs := strings.ToLower(rep.Codecs + set.Codecs)
	switch {
	case videoCodecRe.MatchString(codecs):
		return "video"
	case audioCodecRe.MatchString(codecs):
		return "audio"
	case rep.Height > 0 || set.Height > 0:
		return "video"
	}
	return "audio"
}

var (
	videoCodecRe = regexp.MustCompile(`avc|hvc|hev|vp0?9|av01|vp8`)
	audioCodecRe = regexp.MustCompile(`mp4a|opus|vorbis|ac-3|ec-3|flac`)
)

// dashRepVariant describes a representation for ranking, with attributes
// inherited from its AdaptationSet.
func dashRepVariant(set adaptationSet, rep representation) Variant {
	v := Variant{
		URL:       rep.ID,
		Bandwidth: rep.Bandwidth,
		Width:     rep.Width,
		Height:    rep.Height,
		FPS:       parseRate(rep.FrameRate),
		Codecs:    rep.Codecs,
		Channels:  channelsOf(rep.AudioChannels),
		Lang:      set.Lang,
	}
	if v.Width == 0 {
		v.Width = set.Width
	}
	if v.Height == 0 {
		v.Height = set.Height
	}
	if v.FPS == 0 {
		v.FPS = parseRate(set.FrameRate)
	}
	if v.Codecs == "" {
		v.Codecs = set.Codecs
	}
	if v.Channels == 0 {
		v.Channels = channelsOf(set.AudioChannels)
	}
	for _, r := range set.Roles {
		if strings.EqualFold(r.Value, "main") {
			v.Default = true
		}
	}
	return v
}

func protected(set adaptationSet, rep representation) bool {
	return len(set.ContentProtection) > 0 || len(rep.ContentProtection) > 0
}

// pickPeriod returns the period to download: the requested one, else the
// longest (a pre-roll ad period is usually the shorter one).
func pickPeriod(doc *mpdDoc, periodID string) (*mpdPeriod, float64, error) {
	mpdDuration := parseISODuration(doc.MediaPresentationDuration)
	if len(doc.Periods) == 0 {
		return nil, 0, errors.New("the manifest has no periods")
	}
	var best *mpdPeriod
	bestDur := -1.0
	for i := range doc.Periods {
		p := &doc.Periods[i]
		d := parseISODuration(p.Duration)
		if d == 0 && len(doc.Periods) == 1 {
			d = mpdDuration
		}
		if periodID != "" {
			if p.ID == periodID {
				if d == 0 {
					d = mpdDuration
				}
				return p, d, nil
			}
			continue
		}
		if d > bestDur {
			best, bestDur = p, d
		}
	}
	if periodID != "" {
		return nil, 0, fmt.Errorf("period %q is no longer in the manifest", periodID)
	}
	if bestDur <= 0 {
		bestDur = mpdDuration
	}
	return best, bestDur, nil
}

// findRepresentation locates a track of wantKind in the period: repID when
// given, else the best by the same rules as HLS (video: pixels, bandwidth,
// fps under the Quality cap; audio: main role, channels, bandwidth).
func findRepresentation(doc *mpdDoc, base string, period *mpdPeriod, periodDuration float64, repID, wantKind string, q qualityPrefs) (*dashTrack, error) {
	mpdBase := joinBase(base, doc.BaseURL)

	type cand struct {
		set adaptationSet
		rep representation
		v   Variant
	}
	var cands []cand
	found, drm := false, false
	for _, set := range period.AdaptationSets {
		for _, rep := range set.Representations {
			if dashKind(set, rep) != wantKind {
				continue
			}
			found = true
			if repID != "" && rep.ID != repID {
				continue
			}
			if protected(set, rep) {
				drm = true
				continue
			}
			cands = append(cands, cand{set, rep, dashRepVariant(set, rep)})
		}
	}
	if len(cands) == 0 {
		if drm {
			return nil, fmt.Errorf("%w (DASH ContentProtection on the %s track)", ErrDRM, wantKind)
		}
		if found && repID != "" {
			return nil, fmt.Errorf("representation %q is no longer in the manifest", repID)
		}
		return nil, fmt.Errorf("the manifest contains no %s track", wantKind)
	}

	vs := make([]Variant, len(cands))
	for i, c := range cands {
		vs[i] = c.v
	}
	var order []int
	if wantKind == "video" {
		order = rankVideo(vs, q)
	} else {
		order = rankAudio(vs)
	}
	var firstErr error
	for _, i := range order {
		t, err := buildDashTrack(mpdBase, *period, cands[i].set, cands[i].rep, periodDuration)
		if err == nil {
			return t, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

/* ------------------------------------------------------------------ */
/* download                                                            */
/* ------------------------------------------------------------------ */

func downloadDashTrack(j *Job, f *fetcher, track *dashTrack, dest string) error {
	run := j.segmentTrack(trackName(dest), track.Segments, track.Segments)
	if track.Init != nil {
		for i := range run {
			run[i].Init = track.Init
		}
	}
	return writeRun(j, f, newKeyCache(), run, dest)
}

// loadMPD fetches and parses a manifest, returning it with the URL it was
// served from: BaseURLs and templates resolve against that, not the request.
func loadMPD(j *Job, f *fetcher, u string) (*mpdDoc, string, error) {
	raw, final, err := f.get(j.ctx, u, "", bodyAny)
	if err != nil {
		return nil, "", fmt.Errorf("loading manifest: %w", err)
	}
	doc, err := parseMPD(raw)
	return doc, final, err
}

func runDASH(j *Job) (string, error) {
	if j.spec.URL == "" {
		return "", errors.New("no DASH manifest URL")
	}
	f, err := newJobFetcher(j)
	if err != nil {
		return "", err
	}

	j.setStage(StageReading)
	doc, final, err := loadMPD(j, f, j.spec.URL)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(doc.Type, "dynamic") {
		j.logf("warn", "live DASH manifest; only the current window will be captured")
	}
	period, periodDur, err := pickPeriod(doc, j.spec.PeriodID)
	if err != nil {
		return "", err
	}
	if len(doc.Periods) > 1 {
		j.logf("info", "manifest has %d periods; downloading period %q (%.1fs)", len(doc.Periods), period.ID, periodDur)
	}
	q := qualityPrefs{MaxHeight: j.spec.Quality.MaxHeight, HighFPS: j.spec.Quality.HighFPS}

	// A video track that cannot be found is fine when audio exists (an
	// audio-only manifest); an explicit selection that cannot be found is not.
	videoTrack, verr := findRepresentation(doc, final, period, periodDur, j.spec.RepID, "video", q)
	audioTrack, aerr := findRepresentation(doc, final, period, periodDur, j.spec.AudioRep, "audio", q)
	for _, e := range []error{verr, aerr} {
		if errors.Is(e, ErrDRM) {
			return "", e
		}
	}
	switch {
	case verr != nil && (j.spec.RepID != "" || aerr != nil):
		return "", verr
	case aerr != nil && j.spec.AudioRep != "":
		return "", fmt.Errorf("audio track: %w", aerr)
	case verr != nil:
		j.logf("info", "%v; continuing with audio only", verr)
	}

	outPath, err := j.resolveOutput()
	if err != nil {
		return outPath, err
	}
	j.setDurationHint(periodDur)
	for _, t := range []*dashTrack{videoTrack, audioTrack} {
		if t != nil {
			j.segsTotal.Add(int64(len(t.Segments)))
		}
	}

	videoPath := ""
	if videoTrack != nil {
		j.logf("info", "picked video representation %q (%dx%d @ %d bps)", videoTrack.Rep.ID,
			videoTrack.Rep.Width, videoTrack.Rep.Height, videoTrack.Rep.Bandwidth)
		j.setStage(StageVideo)
		videoPath = filepath.Join(j.tmpDir, "video.part")
		if err := downloadDashTrack(j, f, videoTrack, videoPath); err != nil {
			return "", err
		}
	}
	audioPath := ""
	if audioTrack != nil {
		j.setStage(StageAudio)
		audioPath = filepath.Join(j.tmpDir, "audio.part")
		if err := downloadDashTrack(j, f, audioTrack, audioPath); err != nil {
			return "", fmt.Errorf("audio track: %w", err)
		}
	}
	// With no video, the audio stream is the sole input to the mux.
	if videoPath == "" {
		videoPath, audioPath = audioPath, ""
	}

	subs := j.dashSubtitles(f, doc, final, period, periodDur)

	j.setStage(StageMuxing)
	return muxOutput(j, muxInput{
		Video:     videoPath,
		Audio:     audioPath,
		Subtitles: subs,
		Output:    outPath,
		Remux:     true,
	})
}

// dashSubtitles fetches explicit subtitles and, with EmbedSubtitles, the
// period's single-file WebVTT representations.
func (j *Job) dashSubtitles(f *fetcher, doc *mpdDoc, base string, period *mpdPeriod, periodDur float64) []subtitleFile {
	var auto []hlsRendition
	if j.spec.EmbedSubtitles && len(j.spec.Subtitles) == 0 {
		mpdBase := joinBase(base, doc.BaseURL)
		for _, set := range period.AdaptationSets {
			for _, rep := range set.Representations {
				mime := strings.ToLower(rep.MimeType + set.MimeType)
				if dashKind(set, rep) != "subtitle" || !strings.Contains(mime, "vtt") {
					continue
				}
				t, err := buildDashTrack(mpdBase, *period, set, rep, periodDur)
				if err != nil || len(t.Segments) != 1 {
					continue
				}
				auto = append(auto, hlsRendition{URI: t.Segments[0].URL, Lang: set.Lang, Name: rep.ID})
				break // one per language set
			}
		}
	}
	return j.downloadSubtitles(f, auto)
}
