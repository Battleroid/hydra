package media

import (
	"sort"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Variant is one selectable track in a manifest. For DASH, URL holds the
// representation ID.
type Variant struct {
	URL        string  `json:"url"`
	Bandwidth  int     `json:"bandwidth"` // HLS: AVERAGE-BANDWIDTH when given, else BANDWIDTH
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	FPS        float64 `json:"fps,omitempty"`
	Codecs     string  `json:"codecs,omitempty"`
	AudioGroup string  `json:"audioGroup,omitempty"`

	// Audio renditions / representations.
	Name     string `json:"name,omitempty"`
	Lang     string `json:"lang,omitempty"`
	Channels int    `json:"channels,omitempty"`
	Default  bool   `json:"default,omitempty"` // HLS DEFAULT=YES, DASH Role=main
}

// lowFPS is the frame-rate ceiling preferred unless Quality.HighFPS is set.
const lowFPS = 31

type qualityPrefs struct {
	MaxHeight int
	HighFPS   bool
}

// better reports whether a outranks b: more pixels, then more bandwidth, then
// a higher frame rate.
func better(a, b Variant) bool {
	pa, pb := a.Width*a.Height, b.Width*b.Height
	if pa != pb {
		return pa > pb
	}
	if a.Bandwidth != b.Bandwidth {
		return a.Bandwidth > b.Bandwidth
	}
	return a.FPS > b.FPS
}

// rankVideo returns variant indexes best first. Variants over MaxHeight, and
// (unless HighFPS) over 31 fps, sort after the rest, so they only win when
// nothing else exists. Unknown height or fps never counts against a variant.
func rankVideo(vs []Variant, q qualityPrefs) []int {
	tier := func(v Variant) int {
		t := 0
		if q.MaxHeight > 0 && v.Height > q.MaxHeight {
			t += 2
		}
		if !q.HighFPS && v.FPS > lowFPS {
			t++
		}
		return t
	}
	idx := make([]int, len(vs))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(x, y int) bool {
		a, b := vs[idx[x]], vs[idx[y]]
		if ta, tb := tier(a), tier(b); ta != tb {
			return ta < tb
		}
		return better(a, b)
	})
	return idx
}

// rankAudio returns indexes best first: default/main, then channels, then
// bandwidth.
func rankAudio(vs []Variant) []int {
	idx := make([]int, len(vs))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(x, y int) bool {
		a, b := vs[idx[x]], vs[idx[y]]
		if a.Default != b.Default {
			return a.Default
		}
		if a.Channels != b.Channels {
			return a.Channels > b.Channels
		}
		return a.Bandwidth > b.Bandwidth
	})
	return idx
}

// PickVariant returns the index of the variant a job would auto-pick for q,
// or -1 for an empty list.
func PickVariant(vs []Variant, q core.Quality) int {
	if len(vs) == 0 {
		return -1
	}
	return rankVideo(vs, qualityPrefs{MaxHeight: q.MaxHeight, HighFPS: q.HighFPS})[0]
}

func (v hlsVariant) public() Variant {
	return Variant{
		URL: v.URL, Bandwidth: v.Bandwidth, Width: v.Width, Height: v.Height,
		FPS: v.FPS, Codecs: v.Codecs, AudioGroup: v.AudioGroup,
	}
}

// pickVariant chooses the HLS variant to download, or nil if there is none.
func pickVariant(vs []hlsVariant, q core.Quality) *hlsVariant {
	pub := make([]Variant, len(vs))
	for i, v := range vs {
		pub[i] = v.public()
	}
	i := PickVariant(pub, q)
	if i < 0 {
		return nil
	}
	return &vs[i]
}

// pickAudio returns the audio rendition that belongs with the chosen variant:
// DEFAULT=YES, else the most channels. A variant with no AUDIO group carries
// its own sound (nil). With no variant at all (an audio-only master) every
// declared rendition is a candidate.
func pickAudio(pl *hlsPlaylist, v *hlsVariant) *hlsRendition {
	var cands []hlsRendition
	switch {
	case v != nil && v.AudioGroup == "":
		return nil
	case v != nil:
		cands = pl.AudioRenditions[v.AudioGroup]
	default:
		groups := make([]string, 0, len(pl.AudioRenditions))
		for g := range pl.AudioRenditions {
			groups = append(groups, g)
		}
		sort.Strings(groups) // deterministic across runs
		for _, g := range groups {
			cands = append(cands, pl.AudioRenditions[g]...)
		}
	}
	var withURI []hlsRendition
	for _, r := range cands {
		if r.URI != "" {
			withURI = append(withURI, r)
		}
	}
	if len(withURI) == 0 {
		return nil // the group's renditions are muxed into the variant
	}
	vs := make([]Variant, len(withURI))
	for i, r := range withURI {
		vs[i] = Variant{Channels: r.Channels, Default: r.IsDefault}
	}
	best := withURI[rankAudio(vs)[0]]
	return &best
}
