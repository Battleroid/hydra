package extract

import (
	"bytes"
	"encoding/xml"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The inspectors here are deliberately minimal fallbacks used only when the
// media package's hooks are not wired in. They read what ranking needs
// (variants, duration, DRM) and nothing else.

var attrRE = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func hlsAttrs(s string) map[string]string {
	m := map[string]string{}
	for _, kv := range attrRE.FindAllStringSubmatch(s, -1) {
		m[kv[1]] = strings.Trim(kv[2], `"`)
	}
	return m
}

func resolveRef(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	u, err := b.Parse(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	return u.String()
}

func inspectHLS(body, base string) (*Manifest, error) {
	if !strings.HasPrefix(strings.TrimLeft(strings.TrimPrefix(body, "\xEF\xBB\xBF"), " \t\r\n"), "#EXTM3U") {
		return nil, errors.New("missing #EXTM3U")
	}
	m := &Manifest{Kind: "hls", Live: true}
	var pending map[string]string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			m.Master = true
			pending = hlsAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			a := hlsAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if a["TYPE"] == "AUDIO" && a["URI"] != "" {
				m.Audio = append(m.Audio, Variant{URL: resolveRef(base, a["URI"])})
			}
		case strings.HasPrefix(line, "#EXT-X-KEY:"), strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			a := hlsAttrs(line[strings.IndexByte(line, ':')+1:])
			method, format := a["METHOD"], strings.ToLower(a["KEYFORMAT"])
			if method != "" && method != "NONE" {
				m.Encryption = method
			}
			if strings.HasPrefix(method, "SAMPLE-AES") && format != "" && format != "identity" {
				m.DRM = true
				m.Encryption = method + " " + format
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			v := strings.TrimPrefix(line, "#EXTINF:")
			if i := strings.IndexByte(v, ','); i >= 0 {
				v = v[:i]
			}
			if d, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				m.Duration += d
			}
		case line == "#EXT-X-ENDLIST" || strings.HasPrefix(line, "#EXT-X-PLAYLIST-TYPE:VOD"):
			m.Live = false
		case line != "" && !strings.HasPrefix(line, "#") && pending != nil:
			v := Variant{URL: resolveRef(base, line), Codecs: pending["CODECS"]}
			v.Bandwidth, _ = strconv.Atoi(pending["BANDWIDTH"])
			if res := strings.SplitN(pending["RESOLUTION"], "x", 2); len(res) == 2 {
				v.Width, _ = strconv.Atoi(res[0])
				v.Height, _ = strconv.Atoi(res[1])
			}
			v.FPS, _ = strconv.ParseFloat(pending["FRAME-RATE"], 64)
			m.Variants = append(m.Variants, v)
			pending = nil
		}
	}
	if m.Master {
		m.Live = false
		m.Duration = 0
	}
	return m, nil
}

type mpdXML struct {
	Type     string `xml:"type,attr"`
	Duration string `xml:"mediaPresentationDuration,attr"`
	Periods  []struct {
		Sets []struct {
			MimeType    string     `xml:"mimeType,attr"`
			ContentType string     `xml:"contentType,attr"`
			Protection  []struct{} `xml:"ContentProtection"`
			Reps        []struct {
				ID         string     `xml:"id,attr"`
				MimeType   string     `xml:"mimeType,attr"`
				Bandwidth  int        `xml:"bandwidth,attr"`
				Width      int        `xml:"width,attr"`
				Height     int        `xml:"height,attr"`
				FrameRate  string     `xml:"frameRate,attr"`
				Codecs     string     `xml:"codecs,attr"`
				Protection []struct{} `xml:"ContentProtection"`
			} `xml:"Representation"`
		} `xml:"AdaptationSet"`
	} `xml:"Period"`
}

var isoDurRE = regexp.MustCompile(`^P(?:(\d+(?:\.\d+)?)D)?(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

func isoDuration(s string) float64 {
	m := isoDurRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	mult := []float64{0, 86400, 3600, 60, 1}
	var d float64
	for i := 1; i <= 4; i++ {
		if m[i] != "" {
			f, _ := strconv.ParseFloat(m[i], 64)
			d += f * mult[i]
		}
	}
	return d
}

func parseFrameRate(s string) float64 {
	if a, b, ok := strings.Cut(s, "/"); ok {
		n, _ := strconv.ParseFloat(a, 64)
		d, _ := strconv.ParseFloat(b, 64)
		if d > 0 {
			return n / d
		}
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func inspectDASH(body []byte, base string) (*Manifest, error) {
	var x mpdXML
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&x); err != nil {
		return nil, err
	}
	m := &Manifest{Kind: "dash", Master: true, Live: x.Type == "dynamic", Duration: isoDuration(x.Duration)}
	for _, p := range x.Periods {
		for _, as := range p.Sets {
			if len(as.Protection) > 0 {
				m.DRM = true
			}
			for _, r := range as.Reps {
				if len(r.Protection) > 0 {
					m.DRM = true
				}
				mt := r.MimeType
				if mt == "" {
					mt = as.MimeType
				}
				v := Variant{URL: base, Bandwidth: r.Bandwidth, Width: r.Width, Height: r.Height, FPS: parseFrameRate(r.FrameRate), Codecs: r.Codecs}
				if strings.HasPrefix(mt, "audio/") || as.ContentType == "audio" {
					m.Audio = append(m.Audio, v)
				} else {
					m.Variants = append(m.Variants, v)
				}
			}
		}
	}
	if m.DRM {
		m.Encryption = "ContentProtection"
	}
	return m, nil
}
