package media

import (
	"sort"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Manifest summarises a manifest for ranking, without downloading anything.
// Variants come best first (pixels, bandwidth, fps; see PickVariant for the
// Quality-aware choice). Audio lists separate audio renditions/representations.
type Manifest struct {
	Kind       string    `json:"kind"`
	Master     bool      `json:"master"`
	Variants   []Variant `json:"variants"`
	Duration   float64   `json:"duration"`
	Live       bool      `json:"live"`
	DRM        bool      `json:"drm"`
	Encryption string    `json:"encryption,omitempty"` // "", "AES-128", "SAMPLE-AES", ...
	Audio      []Variant `json:"audio,omitempty"`
}

// InspectHLS parses an HLS playlist. baseURL must be the URL the body was
// served from (after redirects) so relative variant URIs resolve correctly.
// A media playlist yields one variant: the playlist itself.
func InspectHLS(body, baseURL string) (*Manifest, error) {
	pl, err := parseHLSPlaylist(body, baseURL)
	if err != nil {
		return nil, err
	}
	m := &Manifest{Kind: core.KindHLS, Master: pl.IsMaster, Duration: pl.Duration}
	if !pl.IsMaster {
		m.Live = pl.IsLive
		m.Variants = []Variant{{URL: baseURL}}
	}
	for _, v := range pl.Variants {
		m.Variants = append(m.Variants, v.public())
	}
	sortBest(m.Variants)

	groups := make([]string, 0, len(pl.AudioRenditions))
	for g := range pl.AudioRenditions {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		for _, r := range pl.AudioRenditions[g] {
			if r.URI == "" {
				continue
			}
			m.Audio = append(m.Audio, Variant{
				URL: r.URI, AudioGroup: r.Group, Name: r.Name, Lang: r.Lang,
				Channels: r.Channels, Default: r.IsDefault,
			})
		}
	}

	keys := append([]hlsKey(nil), pl.SessionKeys...)
	for _, s := range pl.Segments {
		if s.Key != nil {
			keys = append(keys, *s.Key)
		}
	}
	for i := range keys {
		k := &keys[i]
		if isDRMKey(k) {
			m.DRM, m.Encryption = true, k.Method
			break
		}
		if m.Encryption == "" {
			m.Encryption = k.Method
		}
	}
	return m, nil
}

// InspectDASH parses an MPD. Any ContentProtection element marks it as DRM.
func InspectDASH(body []byte, baseURL string) (*Manifest, error) {
	doc, err := parseMPD(body)
	if err != nil {
		return nil, err
	}
	m := &Manifest{
		Kind:     core.KindDASH,
		Master:   true,
		Live:     strings.EqualFold(doc.Type, "dynamic"),
		Duration: parseISODuration(doc.MediaPresentationDuration),
	}
	sum := 0.0
	for _, p := range doc.Periods {
		sum += parseISODuration(p.Duration)
		for _, set := range p.AdaptationSets {
			for _, rep := range set.Representations {
				if protected(set, rep) {
					m.DRM = true
					m.Encryption = "cenc"
				}
				switch dashKind(set, rep) {
				case "video":
					m.Variants = append(m.Variants, dashRepVariant(set, rep))
				case "audio":
					m.Audio = append(m.Audio, dashRepVariant(set, rep))
				}
			}
			if len(set.ContentProtection) > 0 {
				m.DRM = true
				m.Encryption = "cenc"
			}
		}
	}
	if m.Duration == 0 {
		m.Duration = sum
	}
	sortBest(m.Variants)
	order := rankAudio(m.Audio)
	sorted := make([]Variant, len(order))
	for i, k := range order {
		sorted[i] = m.Audio[k]
	}
	m.Audio = sorted
	return m, nil
}

func sortBest(vs []Variant) {
	sort.SliceStable(vs, func(i, j int) bool { return better(vs[i], vs[j]) })
}
