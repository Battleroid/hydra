package media

import (
	"errors"
	"strings"
	"testing"
)

func mustMPD(t *testing.T, s string) *mpdDoc {
	t.Helper()
	doc, err := parseMPD([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func trackFor(t *testing.T, doc *mpdDoc, base, repID, kind string, q qualityPrefs) *dashTrack {
	t.Helper()
	p, d, err := pickPeriod(doc, "")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := findRepresentation(doc, base, p, d, repID, kind, q)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func segURLs(tr *dashTrack) []string {
	var out []string
	for _, s := range tr.Segments {
		out = append(out, s.URL+s.ByteRange)
	}
	return out
}

const timelineMPD = `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT8S">
  <BaseURL>media/</BaseURL>
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" frameRate="30000/1001" codecs="avc1.64001f">
      <SegmentTemplate timescale="1000" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/t$Time$.m4s">
        <SegmentTimeline>
          <S t="0" d="2000" r="2"/>
          <S d="1000"/>
          <S d="1000" r="-1"/>
        </SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v720" bandwidth="2000000" width="1280" height="720"/>
      <Representation id="v1080" bandwidth="4000000" width="1920" height="1080"/>
      <Representation id="v1080hfr" bandwidth="6000000" width="1920" height="1080" frameRate="60"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en">
      <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>
      <SegmentTemplate timescale="48000" duration="96000" startNumber="5" media="$RepresentationID$/n$Number%05d$.m4s" initialization="$RepresentationID$/init.mp4"/>
      <Representation id="a-stereo" bandwidth="128000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="main"/>
      <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>
      <SegmentTemplate timescale="48000" duration="96000" media="$RepresentationID$/n$Number$.m4s"/>
      <Representation id="a-main" bandwidth="96000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en">
      <AudioChannelConfiguration schemeIdUri="tag:dolby.com,2014:dash:audio_channel_configuration:2011" value="F801"/>
      <SegmentTemplate timescale="48000" duration="96000" media="$RepresentationID$/n$Number$.m4s"/>
      <Representation id="a-51" bandwidth="384000"/>
    </AdaptationSet>
  </Period>
</MPD>`

func TestDASHTemplateTimeline(t *testing.T) {
	doc := mustMPD(t, timelineMPD)
	base := "https://cdn.example/show/manifest.mpd"
	tr := trackFor(t, doc, base, "", "video", qualityPrefs{})
	if tr.Rep.ID != "v1080" { // 60 fps variant loses without HighFPS
		t.Fatalf("picked %s", tr.Rep.ID)
	}
	if tr.Init == nil || tr.Init.URL != "https://cdn.example/show/media/v1080/init.mp4" {
		t.Fatalf("init %+v", tr.Init)
	}
	want := []string{"t0", "t2000", "t4000", "t6000", "t7000"} // r=-1 fills to PT8S
	got := segURLs(tr)
	if len(got) != len(want) {
		t.Fatalf("segments %v", got)
	}
	for i, w := range want {
		if got[i] != "https://cdn.example/show/media/v1080/"+w+".m4s" {
			t.Errorf("segment %d = %s", i, got[i])
		}
	}
	if hfr := trackFor(t, doc, base, "", "video", qualityPrefs{HighFPS: true}); hfr.Rep.ID != "v1080hfr" {
		t.Errorf("HighFPS picked %s", hfr.Rep.ID)
	}
	if capped := trackFor(t, doc, base, "", "video", qualityPrefs{MaxHeight: 720}); capped.Rep.ID != "v720" {
		t.Errorf("capped picked %s", capped.Rep.ID)
	}
	if v := dashRepVariant(doc.Periods[0].AdaptationSets[0], doc.Periods[0].AdaptationSets[0].Representations[0]); v.FPS < 29.96 || v.FPS > 29.98 || v.Codecs != "avc1.64001f" {
		t.Errorf("set-level attributes not inherited: %+v", v)
	}
}

func TestDASHTemplateDurationAndAudioPick(t *testing.T) {
	doc := mustMPD(t, timelineMPD)
	base := "https://cdn.example/show/manifest.mpd"
	// Role=main beats more channels and more bandwidth.
	a := trackFor(t, doc, base, "", "audio", qualityPrefs{})
	if a.Rep.ID != "a-main" {
		t.Fatalf("picked audio %s", a.Rep.ID)
	}
	st := trackFor(t, doc, base, "a-stereo", "audio", qualityPrefs{})
	got := segURLs(st)
	if len(got) != 4 || got[0] != "https://cdn.example/show/media/a-stereo/n00005.m4s" || got[3] != "https://cdn.example/show/media/a-stereo/n00008.m4s" {
		t.Fatalf("duration-template segments %v", got)
	}
	// Without the main role, the 5.1 set (Dolby mask F801 = 6 channels) wins.
	doc.Periods[0].AdaptationSets[2].Roles = nil
	if a := trackFor(t, doc, base, "", "audio", qualityPrefs{}); a.Rep.ID != "a-51" {
		t.Fatalf("picked audio %s", a.Rep.ID)
	}
}

func TestDASHSegmentListAndBase(t *testing.T) {
	doc := mustMPD(t, `<MPD mediaPresentationDuration="PT6S"><Period>
  <AdaptationSet contentType="video">
    <Representation id="list" bandwidth="1" width="640" height="360">
      <SegmentList timescale="1" duration="2">
        <Initialization sourceURL="init.mp4" range="0-799"/>
        <SegmentURL media="seg1.m4s"/>
        <SegmentURL media="seg2.m4s" mediaRange="100-199"/>
      </SegmentList>
    </Representation>
  </AdaptationSet>
  <AdaptationSet mimeType="audio/mp4">
    <Representation id="single" bandwidth="64000" codecs="mp4a.40.2">
      <BaseURL>https://audio.example/a/track.m4a</BaseURL>
      <SegmentBase indexRange="800-1000"><Initialization range="0-799"/></SegmentBase>
    </Representation>
  </AdaptationSet>
</Period></MPD>`)
	base := "https://cdn.example/x/m.mpd"
	v := trackFor(t, doc, base, "", "video", qualityPrefs{})
	if v.Init.URL != "https://cdn.example/x/init.mp4" || v.Init.ByteRange != "bytes=0-799" {
		t.Fatalf("list init %+v", v.Init)
	}
	if got := strings.Join(segURLs(v), " "); got != "https://cdn.example/x/seg1.m4s https://cdn.example/x/seg2.m4sbytes=100-199" {
		t.Fatalf("list segments %s", got)
	}
	a := trackFor(t, doc, base, "", "audio", qualityPrefs{})
	if got := segURLs(a); len(got) != 1 || got[0] != "https://audio.example/a/track.m4a" || a.Init != nil {
		t.Fatalf("segment base %v init %+v", got, a.Init)
	}
}

func TestDASHContentProtectionIsDRM(t *testing.T) {
	setLevel := `<MPD mediaPresentationDuration="PT4S"><Period>
  <AdaptationSet mimeType="video/mp4">
    <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>
    <ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"/>
    <SegmentTemplate duration="2" media="v$Number$.m4s"/>
    <Representation id="v" bandwidth="1" width="640" height="360"/>
  </AdaptationSet>
</Period></MPD>`
	repLevel := strings.Replace(strings.Replace(setLevel, `<ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>
    <ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"/>`, "", 1),
		`<Representation id="v" bandwidth="1" width="640" height="360"/>`,
		`<Representation id="v" bandwidth="1" width="640" height="360"><ContentProtection schemeIdUri="urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95"/></Representation>`, 1)

	for name, body := range map[string]string{"set": setLevel, "representation": repLevel} {
		t.Run(name, func(t *testing.T) {
			doc := mustMPD(t, body)
			p, d, _ := pickPeriod(doc, "")
			if _, err := findRepresentation(doc, "http://h/m.mpd", p, d, "", "video", qualityPrefs{}); !errors.Is(err, ErrDRM) {
				t.Fatalf("err = %v, want ErrDRM", err)
			}
			m, err := InspectDASH([]byte(body), "http://h/m.mpd")
			if err != nil || !m.DRM {
				t.Fatalf("InspectDASH drm=%v err=%v", m != nil && m.DRM, err)
			}
		})
	}
}

func TestDASHPeriodPick(t *testing.T) {
	doc := mustMPD(t, `<MPD mediaPresentationDuration="PT40S">
<Period id="ad" duration="PT10S"><AdaptationSet mimeType="video/mp4"><SegmentTemplate duration="5" media="ad$Number$.m4s"/><Representation id="v" bandwidth="9" width="1920" height="1080"/></AdaptationSet></Period>
<Period id="main" duration="PT30S"><AdaptationSet mimeType="video/mp4"><SegmentTemplate duration="5" media="m$Number$.m4s"/><Representation id="v" bandwidth="1" width="640" height="360"/></AdaptationSet></Period>
</MPD>`)
	p, d, err := pickPeriod(doc, "")
	if err != nil || p.ID != "main" || d != 30 {
		t.Fatalf("picked %v %v %v", p.ID, d, err)
	}
	tr, err := findRepresentation(doc, "http://h/m.mpd", p, d, "", "video", qualityPrefs{})
	if err != nil || len(tr.Segments) != 6 {
		t.Fatalf("segments %d err %v", len(tr.Segments), err)
	}
	if p, _, _ := pickPeriod(doc, "ad"); p.ID != "ad" {
		t.Fatalf("explicit period ignored")
	}
	if _, _, err := pickPeriod(doc, "gone"); err == nil {
		t.Fatal("missing period accepted")
	}
}

func TestInspectDASH(t *testing.T) {
	m, err := InspectDASH([]byte(timelineMPD), "https://cdn.example/m.mpd")
	if err != nil {
		t.Fatal(err)
	}
	if m.DRM || m.Live || m.Duration != 8 || len(m.Variants) != 3 || len(m.Audio) != 3 {
		t.Fatalf("manifest %+v", m)
	}
	if m.Variants[0].URL != "v1080hfr" || m.Audio[0].URL != "a-main" || m.Audio[1].Channels != 6 {
		t.Fatalf("order: video %s audio %+v", m.Variants[0].URL, m.Audio)
	}
}

func TestExpandDashTemplate(t *testing.T) {
	got := expandDashTemplate("$RepresentationID$/$Number%04d$-$Time$-$Bandwidth$-$$.m4s", "r1", 500, 7, 9000)
	if got != "r1/0007-9000-500-$.m4s" {
		t.Fatalf("got %s", got)
	}
	if d := parseISODuration("PT1H2M3.5S"); d != 3723.5 {
		t.Fatalf("duration %v", d)
	}
}
