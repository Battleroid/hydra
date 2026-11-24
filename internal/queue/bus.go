package queue

import (
	"context"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/store"
)

// broker fans events out to subscribers. Publishing never blocks: a
// subscriber whose buffer is full is sent a resync marker and loses deltas
// until it drains.
type broker struct {
	mu   sync.Mutex
	subs map[chan core.Event]*subState
}

type subState struct{ lagging bool }

const subBuffer = 256

func newBroker() *broker { return &broker{subs: map[chan core.Event]*subState{}} }

func (b *broker) subscribe() (<-chan core.Event, func()) {
	ch := make(chan core.Event, subBuffer)
	b.mu.Lock()
	b.subs[ch] = &subState{}
	b.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			b.mu.Unlock()
			close(ch)
		})
	}
}

func (b *broker) publish(ev core.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, st := range b.subs {
		if st.lagging {
			// Wait for room for the resync marker plus some slack.
			if len(ch) > subBuffer/2 {
				continue
			}
			select {
			case ch <- core.Event{Type: "resync"}:
				st.lagging = false
			default:
			}
			continue
		}
		select {
		case ch <- ev:
		default:
			st.lagging = true
		}
	}
}

// logWriter batches job log lines into the store and publishes them live.
type logWriter struct {
	s    *store.Store
	bus  *broker
	logf func(string, ...any)

	mu  sync.Mutex
	buf []core.LogLine
}

func newLogWriter(s *store.Store, bus *broker, logf func(string, ...any)) *logWriter {
	return &logWriter{s: s, bus: bus, logf: logf}
}

func (w *logWriter) add(l core.LogLine) {
	if len(l.Msg) > 4000 {
		l.Msg = l.Msg[:4000] + "…"
	}
	w.mu.Lock()
	w.buf = append(w.buf, l)
	n := len(w.buf)
	w.mu.Unlock()
	cp := l
	w.bus.publish(core.Event{Type: "log", JobID: l.JobID, Log: &cp})
	if n >= 200 {
		w.flush()
	}
}

// drop discards buffered lines for a job about to be deleted.
func (w *logWriter) drop(id string) {
	w.mu.Lock()
	keep := w.buf[:0]
	for _, l := range w.buf {
		if l.JobID != id {
			keep = append(keep, l)
		}
	}
	w.buf = keep
	w.mu.Unlock()
}

func (w *logWriter) flush() {
	w.mu.Lock()
	lines := w.buf
	w.buf = nil
	w.mu.Unlock()
	if len(lines) == 0 {
		return
	}
	if err := w.s.AddLogs(context.Background(), lines); err != nil {
		// A line for a job deleted meanwhile fails the foreign key; retry
		// one by one so the rest survive.
		w.logf("log batch: %v", err)
		for _, l := range lines {
			_ = w.s.AddLogs(context.Background(), []core.LogLine{l})
		}
	}
}

func (w *logWriter) start(ctx context.Context) {
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				w.flush()
				return
			case <-t.C:
				w.flush()
			}
		}
	}()
}
