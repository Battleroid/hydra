package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// StreamLimits bound the event streams.
type StreamLimits struct {
	PerClient int           // open streams per client address
	Total     int           // open streams in all
	MaxAge    time.Duration // a stream ends after this; EventSource reconnects and its session is checked again
	Heartbeat time.Duration // interval of the keep-alive comment
	// ProgressEvery drops progress events for one job that arrive faster than this.
	ProgressEvery time.Duration
}

// DefaultStreamLimits are used for zero fields.
var DefaultStreamLimits = StreamLimits{PerClient: 8, Total: 200, MaxAge: 5 * time.Minute, Heartbeat: 25 * time.Second, ProgressEvery: 250 * time.Millisecond}

func (l StreamLimits) withDefaults() StreamLimits {
	d := DefaultStreamLimits
	if l.PerClient > 0 {
		d.PerClient = l.PerClient
	}
	if l.Total > 0 {
		d.Total = l.Total
	}
	if l.MaxAge > 0 {
		d.MaxAge = l.MaxAge
	}
	if l.Heartbeat > 0 {
		d.Heartbeat = l.Heartbeat
	}
	if l.ProgressEvery > 0 {
		d.ProgressEvery = l.ProgressEvery
	}
	return d
}

const (
	streamRetry        = 5 * time.Second  // "retry:" the browser waits before reconnecting
	streamQueue        = 64               // events held per stream before it has to resync
	streamWriteTimeout = 15 * time.Second // per write, so a client that stops reading cannot hold a stream
)

var errTooManyStreams = errors.New("web: too many event streams")

// frame is one SSE event, already encoded.
type frame []byte

func newFrame(name string, data []byte) frame {
	return fmt.Appendf(nil, "event: %s\ndata: %s\n\n", name, data)
}

type subscriber struct {
	client string
	ch     chan frame
	missed atomic.Bool
}

// broker fans the queue's events out to every open stream. It holds one
// upstream subscription to Jobs, encodes each event once, and never blocks on
// a slow stream: that stream is marked as having missed events and gets a
// resync frame instead.
type broker struct {
	mu       sync.Mutex
	subs     map[*subscriber]struct{}
	perIP    map[string]int
	lastProg map[string]time.Time
	every    time.Duration

	done     chan struct{}
	doneOnce sync.Once
}

func newBroker() *broker {
	return &broker{subs: map[*subscriber]struct{}{}, perIP: map[string]int{}, lastProg: map[string]time.Time{}, done: make(chan struct{})}
}

func (b *broker) subscribe(client string, lim StreamLimits) (*subscriber, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subs) >= lim.Total || b.perIP[client] >= lim.PerClient {
		return nil, errTooManyStreams
	}
	sub := &subscriber{client: client, ch: make(chan frame, streamQueue)}
	b.subs[sub] = struct{}{}
	b.perIP[client]++
	return sub, nil
}

func (b *broker) unsubscribe(sub *subscriber) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[sub]; !ok {
		return
	}
	delete(b.subs, sub)
	if b.perIP[sub.client]--; b.perIP[sub.client] <= 0 {
		delete(b.perIP, sub.client)
	}
}

// publish queues f on every stream without blocking.
func (b *broker) publish(f frame) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		select {
		case sub.ch <- f:
		default:
			sub.missed.Store(true)
		}
	}
}

func (b *broker) shutdown() { b.doneOnce.Do(func() { close(b.done) }) }

// pump forwards the queue's events until the channel closes or the broker
// shuts down. Progress events for a job closer together than every are
// dropped: the next one supersedes them.
func (b *broker) pump(events <-chan core.Event, now func() time.Time) {
	for {
		select {
		case <-b.done:
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if ev.Type == "progress" {
				t := now()
				b.mu.Lock()
				last := b.lastProg[ev.JobID]
				skip := t.Sub(last) < b.every
				if !skip {
					b.lastProg[ev.JobID] = t
				}
				b.mu.Unlock()
				if skip {
					continue
				}
			} else if ev.Type == "removed" || (ev.Job != nil && ev.Job.Status.Terminal()) {
				b.mu.Lock()
				delete(b.lastProg, ev.JobID)
				b.mu.Unlock()
			}
			data, err := json.Marshal(redactEvent(ev))
			if err != nil {
				continue
			}
			name := ev.Type
			if name == "" {
				name = "message"
			}
			b.publish(newFrame(name, data))
		}
	}
}

// events is GET /events and GET /api/v1/events: the queue as Server-Sent
// Events. Event names are the core.Event types (job, progress, log, removed)
// plus resync, which means "you missed events, reload what you show".
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	lim := s.limits
	select {
	case <-s.broker.done:
		s.fail(w, r, http.StatusServiceUnavailable, "The server is shutting down.")
		return
	default:
	}
	sub, err := s.broker.subscribe(s.clientIP(r), lim)
	if err != nil {
		w.Header().Set("Retry-After", "30")
		s.fail(w, r, http.StatusTooManyRequests, "Too many open event streams.")
		return
	}
	defer s.broker.unsubscribe(sub)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	send := func(b []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)) // not every ResponseWriter supports it; the write still works
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	retry := fmt.Appendf(nil, "retry: %d\n\n", streamRetry.Milliseconds())
	if !send(append(retry, newFrame("hello", []byte("{}"))...)) {
		return
	}
	resync := func() bool {
		if !sub.missed.Swap(false) {
			return true
		}
		return send(newFrame("resync", []byte("{}")))
	}

	life := time.NewTimer(lim.MaxAge)
	defer life.Stop()
	beat := time.NewTicker(lim.Heartbeat)
	defer beat.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.broker.done:
			send(retry)
			return
		case <-life.C:
			send(retry)
			return
		case <-beat.C:
			if sub.missed.Load() {
				if !resync() {
					return
				}
			} else if !send([]byte(": ping\n\n")) {
				return
			}
		case f := <-sub.ch:
			if !send(f) || !resync() {
				return
			}
		}
	}
}
