package web_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// stream is an open /events connection read in the background.
type stream struct {
	t      *testing.T
	res    *http.Response
	frames chan frame
	cancel context.CancelFunc
}

type frame struct{ name, data string }

func (e *env) openStream(path string, bearer bool) *stream {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url(path), nil)
	c := e.c
	if bearer {
		req.Header.Set("Authorization", "Bearer env-secret")
		c = &http.Client{}
	}
	res, err := c.Do(req)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	s := &stream{t: e.t, res: res, frames: make(chan frame, 256), cancel: cancel}
	if res.StatusCode != 200 {
		cancel()
		_ = res.Body.Close()
		return s
	}
	go func() {
		defer close(s.frames)
		defer func() { _ = res.Body.Close() }()
		sc := bufio.NewScanner(res.Body)
		var f frame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f != (frame{}) {
					s.frames <- f
				}
				f = frame{}
			case strings.HasPrefix(line, "event: "):
				f.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			case strings.HasPrefix(line, ":"):
				s.frames <- frame{name: "comment", data: line}
			case strings.HasPrefix(line, "retry: "):
				s.frames <- frame{name: "retry", data: strings.TrimPrefix(line, "retry: ")}
			}
		}
	}()
	e.t.Cleanup(cancel)
	return s
}

// next waits for a frame named name, skipping others.
func (s *stream) next(name string, within time.Duration) (frame, bool) {
	s.t.Helper()
	deadline := time.After(within)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				return frame{}, false
			}
			if f.name == name {
				return f, true
			}
		case <-deadline:
			return frame{}, false
		}
	}
}

func TestSSEDeliversEvents(t *testing.T) {
	e := newEnv(t)
	e.login()
	s := e.openStream("/events", false)
	if s.res.StatusCode != 200 || s.res.Header.Get("Content-Type") != "text/event-stream" || s.res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("stream: %d %v", s.res.StatusCode, s.res.Header)
	}
	if f, ok := s.next("retry", 2*time.Second); !ok || f.data != "5000" {
		t.Fatalf("the stream must tell EventSource to wait 5 s: %+v %v", f, ok)
	}
	if _, ok := s.next("hello", 2*time.Second); !ok {
		t.Fatal("no hello")
	}

	// The browser's actions and the worker's events arrive as the core.Event JSON, under the event's own name.
	j, err := e.jobs.Submit(context.Background(), core.Request{PageURL: "https://example.com/live", Headers: core.Headers{Cookie: "TOPSECRET"}})
	if err != nil {
		t.Fatal(err)
	}
	// The queue logs the submission, then announces the job.
	f, ok := s.next("log", 2*time.Second)
	if !ok || !strings.Contains(f.data, "queued") {
		t.Fatalf("log event: %+v", f)
	}
	if f, ok = s.next("job", 2*time.Second); !ok {
		t.Fatal("no job event")
	}
	var ev core.Event
	if err := json.Unmarshal([]byte(f.data), &ev); err != nil || ev.Type != "job" || ev.JobID != j.ID || ev.Job == nil || ev.Job.Status != core.StatusQueued {
		t.Errorf("job event: %+v %v", ev, err)
	}
	if strings.Contains(f.data, "TOPSECRET") {
		t.Error("the stream leaked a forwarded cookie")
	}
	e.jobs.Emit(core.Event{Type: "progress", JobID: j.ID, Progress: &core.Progress{Percent: 12.5, SpeedBps: 1e6}})
	if f, ok = s.next("progress", 2*time.Second); !ok || !strings.Contains(f.data, `"percent":12.5`) {
		t.Errorf("progress event: %+v", f)
	}
	_ = e.jobs.Delete(context.Background(), j.ID, false)
	if f, ok = s.next("removed", 2*time.Second); !ok || !strings.Contains(f.data, j.ID) {
		t.Errorf("removed event: %+v", f)
	}
	e.jobs.Emit(core.Event{Type: "resync"})
	if _, ok = s.next("resync", 2*time.Second); !ok {
		t.Error("an upstream resync must reach the browser")
	}
}

func TestSSEProgressIsThrottledPerJob(t *testing.T) {
	e := newEnvLimits(t, web.StreamLimits{ProgressEvery: 300 * time.Millisecond})
	e.login()
	s := e.openStream("/events", false)
	s.next("hello", 2*time.Second)
	for i := range 25 {
		e.jobs.Emit(core.Event{Type: "progress", JobID: "a", Progress: &core.Progress{Percent: float64(i)}})
	}
	e.jobs.Emit(core.Event{Type: "progress", JobID: "b", Progress: &core.Progress{Percent: 1}}) // another job is not throttled with it
	e.jobs.Emit(core.Event{Type: "job", JobID: "a", Job: &core.Job{ID: "a"}})                   // state changes are never dropped
	got := map[string]int{}
	deadline := time.After(1 * time.Second)
loop:
	for {
		select {
		case f := <-s.frames:
			var ev core.Event
			_ = json.Unmarshal([]byte(f.data), &ev)
			got[f.name+":"+ev.JobID]++
		case <-deadline:
			break loop
		}
	}
	if got["progress:a"] > 3 || got["progress:a"] == 0 || got["progress:b"] != 1 || got["job:a"] != 1 {
		t.Errorf("events seen: %v", got)
	}
}

func TestSSEHeartbeatAndMaxAge(t *testing.T) {
	e := newEnvLimits(t, web.StreamLimits{Heartbeat: 40 * time.Millisecond, MaxAge: 400 * time.Millisecond})
	s := e.openStream("/api/v1/events", true)
	if s.res.StatusCode != 200 {
		t.Fatalf("api stream: %d", s.res.StatusCode)
	}
	if _, ok := s.next("comment", 2*time.Second); !ok {
		t.Error("no heartbeat comment: proxies would close an idle stream")
	}
	// After MaxAge the server ends the stream (the browser reconnects, and its session is checked again).
	ended := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-s.frames:
			if !ok {
				return
			}
		case <-ended:
			t.Fatal("the stream outlived its maximum age")
		}
	}
}

func TestSSEAuthAndCaps(t *testing.T) {
	e := newEnvLimits(t, web.StreamLimits{PerClient: 2, Total: 10})
	// No session, no stream.
	if res, _ := e.get("/events", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("signed out /events: %d", res.StatusCode)
	}
	// The API stream wants a token; a stranger gets 401.
	req, _ := http.NewRequest("GET", e.url("/api/v1/events"), nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous /api/v1/events: %d", res.StatusCode)
	}
	// The per-client cap.
	s1 := e.openStream("/api/v1/events", true)
	s2 := e.openStream("/api/v1/events", true)
	s1.next("hello", 2*time.Second)
	s2.next("hello", 2*time.Second)
	s3 := e.openStream("/api/v1/events", true)
	if s3.res.StatusCode != http.StatusTooManyRequests || s3.res.Header.Get("Retry-After") == "" {
		t.Errorf("third stream from one client: %d", s3.res.StatusCode)
	}
	// Closing one frees a slot.
	s1.cancel()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s4 := e.openStream("/api/v1/events", true)
		if s4.res.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a stream closed: %d", s4.res.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestShutdownEndsStreams(t *testing.T) {
	e := newEnv(t)
	s := e.openStream("/api/v1/events", true)
	s.next("hello", 2*time.Second)
	done := make(chan struct{})
	go func() {
		e.srv.Shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	ended := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-s.frames:
			if !ok {
				if e.jobs.Subscribers() != 0 {
					t.Errorf("the queue subscription was not released: %d", e.jobs.Subscribers())
				}
				return
			}
		case <-ended:
			t.Fatal("an open stream survived Shutdown")
		}
	}
}
