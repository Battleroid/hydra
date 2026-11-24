package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// A retryable failure frees the output name but keeps the work folder with
// the segments already written, for the next attempt (resume.go).
func TestRunReturnsHTTPErrorAndKeepsProgress(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/p.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:1,\ns0.ts\n#EXTINF:1,\ns1.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/s0.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/s1.ts", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond) // s0 is written first
		http.Error(w, "expired", http.StatusForbidden)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	sink := &recSink{}
	j := NewJob("j1", Spec{Kind: core.KindHLS, URL: srv.URL + "/p.m3u8", OutputDir: dir, Filename: "x", Ext: "mp4",
		RetryBackoff: time.Millisecond}, sink)
	_, err := j.Run(context.Background())
	var herr *HTTPError
	if !errors.As(err, &herr) || herr.Status != http.StatusForbidden || !strings.HasSuffix(herr.URL, "/s1.ts") {
		t.Fatalf("err = %v, want *HTTPError 403", err)
	}
	left := strings.Join(listDir(t, dir), " ")
	if strings.Contains(left, "x.mp4") || !strings.Contains(left, "video.part.state") {
		t.Fatalf("left behind: %v", left)
	}
	DiscardWorkDir(dir, "j1")
	if left := listDir(t, dir); len(left) != 0 {
		t.Fatalf("after discard: %v", left)
	}
}

func TestRunDRMRefusedBeforeClaim(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/fp.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://k\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXTINF:1,\ns0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/wv.mpd", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `<MPD mediaPresentationDuration="PT2S"><Period><AdaptationSet mimeType="video/mp4">
<ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"/>
<SegmentTemplate duration="1" media="v$Number$.m4s"/><Representation id="v" bandwidth="1" width="2" height="2"/></AdaptationSet></Period></MPD>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for kind, path := range map[string]string{core.KindHLS: "/fp.m3u8", core.KindDASH: "/wv.mpd"} {
		dir := t.TempDir()
		_, err := NewJob("d", Spec{Kind: kind, URL: srv.URL + path, OutputDir: dir, Filename: "x", Ext: "mp4"}, nil).Run(context.Background())
		if !errors.Is(err, ErrDRM) {
			t.Fatalf("%s: err = %v, want ErrDRM", kind, err)
		}
		if left := listDir(t, dir); len(left) != 0 {
			t.Fatalf("%s: left behind %v", kind, left)
		}
	}
}

func TestRunSkipExisting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:1,\ns0.ts\n#EXT-X-ENDLIST\n")
	}))
	defer srv.Close()
	dir := t.TempDir()
	existing := filepath.Join(dir, "Show.mp4")
	if err := os.WriteFile(existing, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := NewJob("s", Spec{Kind: core.KindHLS, URL: srv.URL + "/p.m3u8", OutputDir: dir, Filename: "Show", Ext: "mp4",
		Overwrite: core.OverwriteSkip}, nil).Run(context.Background())
	if err != nil || !res.Skipped || res.Path != existing {
		t.Fatalf("res %+v err %v", res, err)
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep" {
		t.Fatal("existing file was touched")
	}
}

func TestCancelWhilePaused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:1,\ns0.ts\n#EXT-X-ENDLIST\n")
	}))
	defer srv.Close()
	dir := t.TempDir()
	sink := &recSink{}
	j := NewJob("c", Spec{Kind: core.KindHLS, URL: srv.URL + "/p.m3u8", OutputDir: dir, Filename: "x", Ext: "mp4"}, sink)
	j.Pause()
	if !j.Paused() {
		t.Fatal("not paused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := j.Run(ctx); done <- err }()
	time.Sleep(700 * time.Millisecond)
	if st := sink.last().Stage; st != StagePaused {
		t.Errorf("stage while paused = %q", st)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("err = %v, want ErrCanceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	n := len(sink.progress)
	time.Sleep(600 * time.Millisecond)
	if len(sink.progress) != n {
		t.Fatal("sink called after Run returned")
	}
	if left := listDir(t, dir); len(left) != 0 {
		t.Fatalf("left behind %v", left)
	}
}

func TestResumeRestoresStage(t *testing.T) {
	j := NewJob("r", Spec{}, nil)
	j.setStage(StageVideo)
	j.Pause()
	j.setStage(StageAudio) // stage moves on while paused
	if j.stage() != StagePaused {
		t.Fatalf("stage %q while paused", j.stage())
	}
	j.Resume()
	if j.stage() != StageAudio || j.Paused() {
		t.Fatalf("after resume stage=%q paused=%v", j.stage(), j.Paused())
	}
}
