package media

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const masterM3U8 = `#EXTM3U
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud-hi",NAME="English",LANGUAGE="en",DEFAULT=NO,CHANNELS="2",URI="audio/en_stereo.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud-hi",NAME="English 5.1",LANGUAGE="en",DEFAULT=NO,CHANNELS="6",URI="audio/en_51.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud-lo",NAME="English",LANGUAGE="en",DEFAULT=YES,CHANNELS="2",URI="audio/en_lo.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud-lo",NAME="Commentary",LANGUAGE="en",DEFAULT=NO,CHANNELS="6",URI="audio/commentary.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="subs/en.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English (forced)",LANGUAGE="en",FORCED=YES,URI="subs/en_forced.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=900000,AVERAGE-BANDWIDTH=800000,RESOLUTION=854x480,FRAME-RATE=30.000,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aud-lo",SUBTITLES="subs"
v480/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,AVERAGE-BANDWIDTH=4200000,RESOLUTION=1920x1080,FRAME-RATE=29.970,CODECS="avc1.640028,mp4a.40.2",AUDIO="aud-hi",SUBTITLES="subs"
v1080/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=9000000,AVERAGE-BANDWIDTH=8000000,RESOLUTION=1920x1080,FRAME-RATE=59.940,CODECS="avc1.640032,mp4a.40.2",AUDIO="aud-hi",SUBTITLES="subs"
v1080p60/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,FRAME-RATE=30,CODECS="avc1.64001f,mp4a.40.2",AUDIO="aud-lo"
https://other.example/v720/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3500000,RESOLUTION=1280x720,FRAME-RATE=30,CODECS="avc1.64001f,mp4a.40.2"

v720-muxed/index.m3u8
`

func TestParseHLSMaster(t *testing.T) {
	pl, err := parseHLSPlaylist(masterM3U8, "https://cdn.example/show/master.m3u8?tok=1")
	if err != nil {
		t.Fatal(err)
	}
	if !pl.IsMaster || len(pl.Segments) != 0 {
		t.Fatalf("master=%v segments=%d", pl.IsMaster, len(pl.Segments))
	}
	want := []hlsVariant{
		{URL: "https://cdn.example/show/v480/index.m3u8", Bandwidth: 800000, PeakBandwidth: 900000, Width: 854, Height: 480, FPS: 30, Codecs: "avc1.4d401f,mp4a.40.2", AudioGroup: "aud-lo", SubGroup: "subs"},
		{URL: "https://cdn.example/show/v1080/index.m3u8", Bandwidth: 4200000, PeakBandwidth: 5000000, Width: 1920, Height: 1080, FPS: 29.97, Codecs: "avc1.640028,mp4a.40.2", AudioGroup: "aud-hi", SubGroup: "subs"},
		{URL: "https://cdn.example/show/v1080p60/index.m3u8", Bandwidth: 8000000, PeakBandwidth: 9000000, Width: 1920, Height: 1080, FPS: 59.94, Codecs: "avc1.640032,mp4a.40.2", AudioGroup: "aud-hi", SubGroup: "subs"},
		{URL: "https://other.example/v720/index.m3u8", Bandwidth: 2500000, PeakBandwidth: 2500000, Width: 1280, Height: 720, FPS: 30, Codecs: "avc1.64001f,mp4a.40.2", AudioGroup: "aud-lo"},
		{URL: "https://cdn.example/show/v720-muxed/index.m3u8", Bandwidth: 3500000, PeakBandwidth: 3500000, Width: 1280, Height: 720, FPS: 30, Codecs: "avc1.64001f,mp4a.40.2"},
	}
	if len(pl.Variants) != len(want) {
		t.Fatalf("got %d variants, want %d", len(pl.Variants), len(want))
	}
	for i := range want {
		if pl.Variants[i] != want[i] {
			t.Errorf("variant %d:\n got %+v\nwant %+v", i, pl.Variants[i], want[i])
		}
	}
	if n := len(pl.AudioRenditions["aud-hi"]); n != 2 {
		t.Errorf("aud-hi has %d renditions", n)
	}
	if r := pl.AudioRenditions["aud-lo"][0]; r.URI != "https://cdn.example/show/audio/en_lo.m3u8" || !r.IsDefault || r.Channels != 2 {
		t.Errorf("aud-lo[0] = %+v", r)
	}
	if subs := pl.SubRenditions["subs"]; len(subs) != 2 || !subs[1].Forced {
		t.Errorf("subs = %+v", subs)
	}
}

func TestPickVariantAndAudio(t *testing.T) {
	pl, err := parseHLSPlaylist(masterM3U8, "https://cdn.example/show/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		q         core.Quality
		wantVideo string
		wantAudio string // "" = muxed (no separate audio)
	}{
		// Same pixels as the 60 fps one, but <=31 fps is preferred.
		{"best", core.Quality{}, "v1080/", "audio/en_51.m3u8"},
		{"high fps allowed", core.Quality{HighFPS: true}, "v1080p60/", "audio/en_51.m3u8"},
		// Two 720p variants: higher bandwidth wins; it has no audio group.
		{"capped 720", core.Quality{MaxHeight: 720}, "v720-muxed/", ""},
		{"capped 480", core.Quality{MaxHeight: 480}, "v480/", "audio/en_lo.m3u8"},
		// Nothing fits under the cap: fall back to the best overall.
		{"cap below everything", core.Quality{MaxHeight: 240}, "v1080/", "audio/en_51.m3u8"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := pickVariant(pl.Variants, c.q)
			if v == nil || !strings.Contains(v.URL, c.wantVideo) {
				t.Fatalf("picked %+v, want %s", v, c.wantVideo)
			}
			a := pickAudio(pl, v)
			switch {
			case c.wantAudio == "" && a != nil:
				t.Fatalf("picked audio %s for a muxed variant", a.URI)
			case c.wantAudio != "" && (a == nil || !strings.HasSuffix(a.URI, c.wantAudio)):
				t.Fatalf("audio = %+v, want %s", a, c.wantAudio)
			}
		})
	}
}

func TestRankVideoRules(t *testing.T) {
	vs := []Variant{
		{URL: "a", Width: 1280, Height: 720, Bandwidth: 3000, FPS: 30},
		{URL: "b", Width: 1280, Height: 720, Bandwidth: 3000, FPS: 25}, // same px+bw: higher fps wins
		{URL: "c", Width: 640, Height: 360, Bandwidth: 9000, FPS: 30},  // fewer pixels lose despite bw
		{URL: "d", Width: 3840, Height: 2160, Bandwidth: 20000, FPS: 60},
		{URL: "e", Bandwidth: 50000}, // unknown resolution counts as 0 px
	}
	order := func(q core.Quality) string {
		var b strings.Builder
		for _, i := range rankVideo(vs, qualityPrefs{MaxHeight: q.MaxHeight, HighFPS: q.HighFPS}) {
			b.WriteString(vs[i].URL)
		}
		return b.String()
	}
	if got := order(core.Quality{}); got != "abced" {
		t.Errorf("default order %s", got)
	}
	if got := order(core.Quality{HighFPS: true}); got != "dabce" {
		t.Errorf("high-fps order %s", got)
	}
	if got := order(core.Quality{MaxHeight: 1080, HighFPS: true}); got != "abced" {
		t.Errorf("capped order %s", got)
	}
}

func TestAudioOnlyMasterPicksDefault(t *testing.T) {
	m := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="Stereo",CHANNELS="2",URI="st.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="Surround",CHANNELS="6",URI="51.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="b",NAME="Main",DEFAULT=YES,CHANNELS="2",URI="main.m3u8"
`
	pl, err := parseHLSPlaylist(m, "http://h/x/m.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if !pl.IsMaster {
		t.Fatal("audio-only master not detected")
	}
	if a := pickAudio(pl, nil); a == nil || a.URI != "http://h/x/main.m3u8" {
		t.Fatalf("picked %+v", a)
	}
}

func TestParseHLSMedia(t *testing.T) {
	media := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:100
#EXT-X-MAP:URI="init-a.mp4",BYTERANGE="720@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:1000@720
main.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:1500
main.mp4
#EXT-X-DISCONTINUITY
#EXT-X-CUE-OUT:DURATION=6
#EXT-X-MAP:URI="https://ads.example/init-b.mp4"
#EXTINF:3.0,
https://ads.example/ad0.m4s
#EXTINF:3.0,
https://ads.example/ad1.m4s
#EXT-X-DISCONTINUITY
#EXT-X-MAP:URI="init-a.mp4",BYTERANGE="720@0"
#EXTINF:4.0,
seg/c.m4s
#EXT-X-CUE-OUT:2.5
#EXTINF:2.5,
seg/d.m4s
#EXT-X-CUE-IN
#EXTINF:1.5,
seg/e.m4s
#EXT-X-ENDLIST
`
	pl, err := parseHLSPlaylist(media, "https://cdn.example/v/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if pl.IsLive || pl.IsMaster {
		t.Fatalf("live=%v master=%v", pl.IsLive, pl.IsMaster)
	}
	if pl.Duration != 22 || pl.AdBreaks != 2 {
		t.Fatalf("duration=%v adBreaks=%d", pl.Duration, pl.AdBreaks)
	}
	type row struct {
		url, rng string
		seq      uint64
		disc     int
		ad       bool
		start    float64
		init     string
	}
	want := []row{
		{"https://cdn.example/v/main.mp4", "bytes=720-1719", 100, 0, false, 0, "https://cdn.example/v/init-a.mp4"},
		{"https://cdn.example/v/main.mp4", "bytes=1720-3219", 101, 0, false, 4, "https://cdn.example/v/init-a.mp4"},
		{"https://ads.example/ad0.m4s", "", 102, 1, true, 8, "https://ads.example/init-b.mp4"},
		{"https://ads.example/ad1.m4s", "", 103, 1, true, 11, "https://ads.example/init-b.mp4"},
		{"https://cdn.example/v/seg/c.m4s", "", 104, 2, false, 14, "https://cdn.example/v/init-a.mp4"},
		{"https://cdn.example/v/seg/d.m4s", "", 105, 2, true, 18, "https://cdn.example/v/init-a.mp4"},
		{"https://cdn.example/v/seg/e.m4s", "", 106, 2, false, 20.5, "https://cdn.example/v/init-a.mp4"},
	}
	if len(pl.Segments) != len(want) {
		t.Fatalf("%d segments", len(pl.Segments))
	}
	for i, w := range want {
		s := pl.Segments[i]
		got := row{s.URL, s.ByteRange, s.Seq, s.Disc, s.Ad, s.Start, s.Init.URL}
		if got != w {
			t.Errorf("segment %d:\n got %+v\nwant %+v", i, got, w)
		}
	}
	if pl.Segments[0].Init.ByteRange != "bytes=0-719" {
		t.Errorf("init range %q", pl.Segments[0].Init.ByteRange)
	}

	runs := splitRuns(pl.Segments)
	if len(runs) != 3 || len(runs[0]) != 2 || len(runs[1]) != 2 || len(runs[2]) != 3 {
		t.Fatalf("runs = %d", len(runs))
	}
	if n := distinctInits(runs); n != 2 {
		t.Errorf("distinct inits %d", n)
	}

	ads := adRanges(pl)
	if len(ads) != 2 || ads[0] != (timeRange{8, 14}) || ads[1] != (timeRange{18, 20.5}) {
		t.Fatalf("ad ranges %+v", ads)
	}
	segs, tr := selectSegments(pl, ads)
	if len(segs) != 4 || tr.AdBreaks != 2 || tr.AdSeconds != 8.5 {
		t.Fatalf("kept %d, breaks %d, seconds %v", len(segs), tr.AdBreaks, tr.AdSeconds)
	}
}

// Ad spans marked only on the video playlist must cut the audio playlist too.
func TestAdRangesUnionAcrossTracks(t *testing.T) {
	video := "#EXTM3U\n#EXTINF:2,\nv0.ts\n#EXT-X-CUE-OUT:4\n#EXTINF:2,\nv1.ts\n#EXTINF:2,\nv2.ts\n#EXT-X-CUE-IN\n#EXTINF:2,\nv3.ts\n#EXT-X-ENDLIST\n"
	audio := "#EXTM3U\n#EXTINF:1,\na0.aac\n#EXTINF:1,\na1.aac\n#EXTINF:1,\na2.aac\n#EXTINF:1,\na3.aac\n#EXTINF:1,\na4.aac\n#EXTINF:1,\na5.aac\n#EXTINF:1,\na6.aac\n#EXTINF:1,\na7.aac\n#EXT-X-ENDLIST\n"
	vp, _ := parseHLSPlaylist(video, "http://h/v.m3u8")
	ap, _ := parseHLSPlaylist(audio, "http://h/a.m3u8")
	drop := append(adRanges(vp), adRanges(ap)...)
	segs, tr := selectSegments(ap, drop)
	var names []string
	for _, s := range segs {
		names = append(names, s.URL[len("http://h/"):])
	}
	if got := strings.Join(names, ","); got != "a0.aac,a1.aac,a6.aac,a7.aac" || tr.AdSeconds != 4 || tr.AdBreaks != 1 {
		t.Fatalf("kept %s (%v s, %d breaks)", got, tr.AdSeconds, tr.AdBreaks)
	}
}

func TestParseHLSKeysAndDRM(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		drm     bool
		enc     string
		wantErr bool
	}{
		{"clear", "#EXTM3U\n#EXTINF:1,\na.ts\n#EXT-X-ENDLIST\n", false, "", false},
		{"aes-128", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:1,\na.ts\n", false, "AES-128", false},
		{"sample-aes", "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXTINF:1,\na.ts\n", true, "SAMPLE-AES", false},
		{"widevine ctr", "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI=\"data:x\",KEYFORMAT=\"urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed\"\n#EXTINF:1,\na.m4s\n", true, "SAMPLE-AES-CTR", false},
		{"session key on master", "#EXTM3U\n#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n", true, "SAMPLE-AES", false},
		// Clear AES-128 offered alongside DRM key formats stays downloadable.
		{"identity alongside drm", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXTINF:1,\na.ts\n", false, "AES-128", false},
		{"not m3u8", "<html>", false, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, err := InspectHLS(c.body, "http://h/p.m3u8")
			if c.wantErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.DRM != c.drm || m.Encryption != c.enc {
				t.Fatalf("drm=%v enc=%q", m.DRM, m.Encryption)
			}
		})
	}
}

func TestInspectHLSMaster(t *testing.T) {
	m, err := InspectHLS(masterM3U8, "https://cdn.example/show/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Master || len(m.Variants) != 5 || len(m.Audio) != 4 {
		t.Fatalf("master=%v variants=%d audio=%d", m.Master, len(m.Variants), len(m.Audio))
	}
	if m.Variants[0].URL != "https://cdn.example/show/v1080p60/index.m3u8" {
		t.Errorf("best-first order broken: %s", m.Variants[0].URL)
	}
	if i := PickVariant(m.Variants, core.Quality{MaxHeight: 720}); m.Variants[i].Height != 720 || m.Variants[i].Bandwidth != 3500000 {
		t.Errorf("PickVariant(720) = %+v", m.Variants[i])
	}
	media, err := InspectHLS("#EXTM3U\n#EXTINF:2.5,\na.ts\n#EXTINF:2.5,\nb.ts\n", "https://h/m.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if media.Master || !media.Live || media.Duration != 5 || len(media.Variants) != 1 {
		t.Fatalf("media manifest = %+v", media)
	}
}

// pkcs7 pads and encrypts plaintext the way an HLS packager does.
func encryptAES(t *testing.T, key, iv, plain []byte) []byte {
	t.Helper()
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, buf)
	return out
}

func TestAES128ExplicitAndSequenceIV(t *testing.T) {
	key := []byte("0123456789abcdef")
	explicitIV, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	plain0 := bytes.Repeat([]byte("segment zero "), 50)
	plain1 := bytes.Repeat([]byte("segment one! "), 37)
	var keyHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/key.bin", func(w http.ResponseWriter, r *http.Request) { keyHits.Add(1); _, _ = w.Write(key) })
	mux.HandleFunc("/s0.ts", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(encryptAES(t, key, explicitIV, plain0))
	})
	mux.HandleFunc("/s1.ts", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(encryptAES(t, key, ivForSequence(8), plain1)) // media sequence 7 + 1
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:7\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\",IV=0x00112233445566778899AABBCCDDEEFF\n#EXTINF:1,\ns0.ts\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:1,\ns1.ts\n#EXT-X-ENDLIST\n"
	pl, err := parseHLSPlaylist(body, srv.URL+"/p.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	f := testFetcher(t, 0)
	keys := newKeyCache()
	j := testJob(t, Spec{})
	for i, want := range [][]byte{plain0, plain1} {
		got, err := fetchSegment(j.ctx, f, keys, pl.Segments[i])
		if err != nil {
			t.Fatalf("segment %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("segment %d decrypted wrong", i)
		}
	}
	if n := keyHits.Load(); n != 1 {
		t.Errorf("key fetched %d times, want 1 (cached)", n)
	}
}

func TestSampleAESSegmentIsErrDRM(t *testing.T) {
	seg := hlsSegment{URL: "http://127.0.0.1:1/x", Key: &hlsKey{Method: "SAMPLE-AES"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer srv.Close()
	seg.URL = srv.URL
	_, err := fetchSegment(testJob(t, Spec{}).ctx, testFetcher(t, 0), newKeyCache(), seg)
	if !errors.Is(err, ErrDRM) {
		t.Fatalf("err = %v, want ErrDRM", err)
	}
}
