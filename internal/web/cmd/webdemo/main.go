// Command webdemo serves the hydra web UI on fake data: jobs that move
// through their states with live progress, a small library (with one real
// playable clip when ffmpeg is on the path), rules, and tokens.
//
//	go run ./internal/web/cmd/webdemo -addr :8090
//
// Sign in with the -password value (default "demo"); -password "" opens the UI.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/router"
	"github.com/Battleroid/hydra/internal/web"
	"github.com/Battleroid/hydra/internal/web/webtest"
)

func main() {
	addr := flag.String("addr", ":8090", "listen address")
	password := flag.String("password", "demo", "admin password; empty leaves the UI open")
	public := flag.String("public-url", "", "external URL (default http://localhost<addr>)")
	maxAge := flag.Duration("stream-max-age", 0, "end each event stream after this long (default 5m): to watch the browser reconnect")
	quiet := flag.Bool("static", false, "do not simulate progress: leave the seeded jobs as they are")
	empty := flag.Bool("empty", false, "start with an empty queue, library and proxy pool, to see the empty states")
	flag.Parse()

	d, jobs, lib := webtest.Deps()
	if eng, err := realRules(); err != nil {
		log.Printf("webdemo: using the toy rule engine (%v)", err)
	} else {
		d.Rules = eng // the real router, on the example rule file
	}
	d.Proxies = webtest.NewProxies(300)
	if *empty {
		d.Proxies = &webtest.Proxies{}
	}
	d.AdminPassword = *password
	d.PublicURL = *public
	if d.PublicURL == "" {
		host := *addr
		if len(host) > 0 && host[0] == ':' {
			host = "localhost" + host
		}
		d.PublicURL = "http://" + host
	}
	d.Userscript = []byte("// ==UserScript==\n// @name hydra\n// @match *://*/*\n// ==/UserScript==\nconst SERVER = \"{{SERVER_URL}}\";\n")
	var clip []byte
	if !*empty {
		clip = seed(jobs, lib)
	}

	srv, err := web.NewServerWithLimits(d, web.StreamLimits{MaxAge: *maxAge})
	if err != nil {
		log.Fatal(err)
	}
	httpSrv := &http.Server{Addr: *addr, Handler: srv, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if !*quiet && !*empty {
		go fileFinished(ctx, jobs, lib, clip)
		go simulate(ctx, jobs)
		go animatePieces(ctx, jobs)
	}
	go func() {
		<-ctx.Done()
		srv.Shutdown()
		shut, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shut)
	}()
	if *password == "" {
		log.Printf("webdemo on %s (open, no password)", d.PublicURL)
	} else {
		log.Printf("webdemo on %s (password %q)", d.PublicURL, *password)
	}
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// simulate moves the queue along once a second and adds a download now and then.
func simulate(ctx context.Context, jobs *webtest.Jobs) {
	rng := rand.New(rand.NewPCG(7, 11))
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	hosts := []string{"example.com", "video.example.org", "clips.example.net"}
	titles := []string{"Rack tour part 3", "Evening stream highlights", "How the patch panel works", "Winter mix", "Firmware walkthrough"}
	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			jobs.Step(rng)
			n++
			if n%25 == 0 {
				h, t := hosts[rng.IntN(len(hosts))], titles[rng.IntN(len(titles))]
				_, _ = jobs.Submit(ctx, core.Request{PageURL: fmt.Sprintf("https://%s/watch/%d", h, 1000+rng.IntN(9000)), Title: t})
			}
		}
	}
}

// animatePieces gives every running download a piece map that moves: a
// spread file over five proxies and the direct connection, or HLS video
// and audio with an ad break and segments resumed from disk.
func animatePieces(ctx context.Context, jobs *webtest.Jobs) {
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	sims := map[string]*webtest.PieceSim{}
	n := uint64(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		active, _, _ := jobs.List(ctx, web.JobFilter{Status: []core.Status{core.StatusDownloading, core.StatusMuxing}, Limit: 50})
		for _, j := range active {
			if sims[j.ID] != nil {
				continue
			}
			n++
			var sim *webtest.PieceSim
			if n%2 == 1 {
				sim = webtest.NewPieceSim(n, 10, webtest.SimCarriers(5),
					webtest.SimTrack{Name: "file", Unit: "bytes", Count: 960, Size: 4 << 20, Resumed: 40})
			} else {
				ads := []int{}
				for i := 300; i < 330; i++ {
					ads = append(ads, i)
				}
				sim = webtest.NewPieceSim(n, 8, webtest.SimCarriers(3),
					webtest.SimTrack{Name: "video", Unit: "seconds", Count: 1400, Seconds: 4, Ads: ads},
					webtest.SimTrack{Name: "audio", Unit: "seconds", Count: 1400, Seconds: 4, Ads: ads})
			}
			sims[j.ID] = sim
			jobs.SetPieces(j.ID, sim)
		}
		for id, sim := range sims {
			if sim.Done() {
				continue // the map stays with the job; it just stops moving
			}
			if d := sim.Step(); d != nil {
				jobs.Emit(core.Event{Type: "pieces", JobID: id, Pieces: d})
			}
		}
	}
}

// fileFinished puts a file in the library for every download that finishes, as the router would.
func fileFinished(ctx context.Context, jobs *webtest.Jobs, lib *webtest.Library, clip []byte) {
	events, cancel := jobs.Subscribe()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-events:
			if ev.Type == "job" && ev.Job != nil && ev.Job.Status == core.StatusDone && ev.Job.DestPath != "" {
				lib.Put(ev.Job.DestPath, clip, time.Now())
			}
		}
	}
}

// seed fills the queue and the library and returns the demo clip.
func seed(jobs *webtest.Jobs, lib *webtest.Library) []byte {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	clip := makeClip()
	lib.Put("Clips/example.com/Sample clip.mp4", clip, ago(2*time.Hour))
	lib.Put("Clips/example.com/Rack tour part 1.mp4", bytes.Repeat([]byte("x"), 412_000_000/1000), ago(26*time.Hour))
	lib.Put("Video/720p/Winter mix.mp4", bytes.Repeat([]byte("x"), 88_000), ago(50*time.Hour))
	lib.Put("Inbox/Unsorted.mkv", bytes.Repeat([]byte("x"), 31_000), ago(5*time.Hour))
	lib.Put("Inbox/notes.txt", []byte("hello"), ago(3*time.Hour))
	lib.Free, lib.ExtraUsed = 640_000_000_000, 2_100_000_000_000
	lib.Put("Archive/old.bin", bytes.Repeat([]byte("x"), 1_000_000), ago(900*time.Hour))

	cands := []core.Candidate{
		{URL: "https://cdn.example.com/hls/42/master.m3u8", Source: "hint", Kind: core.KindHLS, Accepted: true, Reason: "highest variant under the 1080 cap; audio rendition present", Height: 1080, Score: 9.4},
		{URL: "https://cdn.example.com/hls/42/720.m3u8", Source: "html:video-tag", Kind: core.KindHLS, Accepted: true, Reason: "valid, but a lower variant of the winner", Height: 720, Score: 7.8},
		{URL: "https://ads.example.com/preroll.mp4", Source: "browser", Kind: core.KindDirect, Reason: "11 s long and from an ad host", Height: 360, Score: 0.6},
		{URL: "blob:https://example.com/3f1c", Source: "hint", Reason: "blob: URLs cannot be fetched outside the page"},
	}
	mk := func(title, host string, st core.Status) core.Job {
		return core.Job{
			Request: core.Request{PageURL: "https://" + host + "/watch/" + fmt.Sprint(rand.IntN(9000)+1000), Title: title}, Status: st, Host: host, Title: title,
			Rule: "example-clips", DestPath: "Clips/" + host + "/" + title + ".mp4",
		}
	}
	done := mk("Sample clip", "example.com", core.StatusDone)
	done.Size = int64(len(clip))
	done.CreatedAt = ago(2 * time.Hour)
	end := ago(2*time.Hour - 3*time.Minute)
	done.EndedAt = &end
	done.Attempts = 1
	done.Resolved = &core.Resolved{Kind: core.KindHLS, URL: "https://cdn.example.com/hls/42/master.m3u8", Ext: "mp4", Width: 640, Height: 360, FPS: 24, Duration: 4, Resolver: "html:video-tag", Candidates: cands,
		Headers: core.Headers{Cookie: "session=SECRET", Referer: "https://example.com/"}}
	done.Request.Headers = core.Headers{Cookie: "session=SECRET", Authorization: "Bearer SECRET"}
	d := jobs.Add(done)
	jobs.SetAttempts(d.ID, []core.Attempt{
		{JobID: d.ID, N: 1, StartedAt: ago(2 * time.Hour), EndedAt: &end, Resolver: "html:video-tag", MediaURL: "https://cdn.example.com/hls/42/master.m3u8"},
	})
	jobs.SetLogs(d.ID, []core.LogLine{
		{JobID: d.ID, At: ago(2 * time.Hour), Level: "info", Msg: "queued https://example.com/watch/42"},
		{JobID: d.ID, At: ago(2*time.Hour - time.Second), Level: "info", Msg: "resolving: 4 candidates, 2 accepted"},
		{JobID: d.ID, At: ago(2*time.Hour - 2*time.Second), Level: "debug", Msg: "rejected https://ads.example.com/preroll.mp4: 11 s long and from an ad host"},
		{JobID: d.ID, At: ago(2*time.Hour - 90*time.Second), Level: "info", Msg: "downloaded 96 segments"},
		{JobID: d.ID, At: end, Level: "info", Msg: "filed as Clips/example.com/Sample clip.mp4"},
	})

	failed := mk("Broken stream", "video.example.org", core.StatusFailed)
	failed.Error = "manifest returned 403: the page needs a cookie that was not sent"
	failed.Attempts = 3
	failed.CreatedAt = ago(40 * time.Minute)
	f := jobs.Add(failed)
	fend := ago(38 * time.Minute)
	jobs.SetAttempts(f.ID, []core.Attempt{
		{JobID: f.ID, N: 1, StartedAt: ago(40 * time.Minute), EndedAt: &fend, Resolver: "html:video-tag", Error: "manifest returned 403"},
		{JobID: f.ID, N: 2, StartedAt: ago(39 * time.Minute), EndedAt: &fend, Resolver: "browser", Error: "manifest returned 403"},
		{JobID: f.ID, N: 3, StartedAt: ago(38 * time.Minute), EndedAt: &fend, Resolver: "ytdlp", Error: "manifest returned 403: the page needs a cookie that was not sent"},
	})
	jobs.SetLogs(f.ID, []core.LogLine{
		{JobID: f.ID, At: ago(40 * time.Minute), Level: "info", Msg: "resolving"},
		{JobID: f.ID, At: ago(38 * time.Minute), Level: "error", Msg: failed.Error},
	})

	p := mk("Evening stream highlights", "example.com", core.StatusDownloading)
	p.Progress = core.Progress{Stage: "downloading", BytesDone: 212_000_000, BytesTotal: 540_000_000, SegsDone: 190, SegsTotal: 482, Percent: 39.2, SpeedBps: 6_400_000, ETASeconds: 51}
	p.Resolved = &core.Resolved{Kind: core.KindHLS, URL: "https://cdn.example.com/hls/77/master.m3u8", Ext: "mp4", Width: 1920, Height: 1080, FPS: 30, Duration: 5400, Resolver: "site:example", Candidates: cands[:2]}
	p.CreatedAt = ago(6 * time.Minute)
	p.Attempts = 1
	jobs.Add(p)

	jobs.Add(mk("Firmware walkthrough", "clips.example.net", core.StatusQueued))
	q := mk("Winter mix", "video.example.org", core.StatusPaused)
	q.Progress = core.Progress{Stage: "paused", BytesDone: 30_000_000, BytesTotal: 120_000_000, Percent: 25}
	jobs.Add(q)
	jobs.Add(mk("Cancelled upload", "clips.example.net", core.StatusCanceled))
	r := mk("Resolving this one", "example.com", core.StatusResolving)
	r.CreatedAt = ago(30 * time.Second)
	jobs.Add(r)
	for i := range 4 {
		o := mk(fmt.Sprintf("Rack tour part %d", i+1), "example.com", core.StatusDone)
		o.Size = 412_000_000 + int64(i)*13_000_000
		o.CreatedAt = ago(time.Duration(26+i*9) * time.Hour)
		jobs.Add(o)
	}
	return clip
}

// makeClip renders a few seconds of test video with ffmpeg, if there is one.
// Without it the demo's player has nothing playable, and says nothing about it.
func makeClip() []byte {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		return bytes.Repeat([]byte("not a real video "), 2000)
	}
	out := filepath.Join(os.TempDir(), "hydra-demo-clip.mp4")
	defer func() { _ = os.Remove(out) }()
	cmd := exec.Command(ff, "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc2=duration=4:size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", "-movflags", "+faststart", out)
	if err := cmd.Run(); err != nil {
		return bytes.Repeat([]byte("not a real video "), 2000)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil
	}
	return b
}

// realRules serves the rules page from the real router, on a copy of
// deploy/rules.example.yaml (run from the repository root), so the guidance
// and the test panel behave as they do in the server.
func realRules() (*router.Engine, error) {
	src, err := os.ReadFile(filepath.Join("deploy", "rules.example.yaml"))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "webdemo-rules")
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "rules.yaml")
	if err := os.WriteFile(p, src, 0o600); err != nil {
		return nil, err
	}
	return router.NewEngine(p)
}
