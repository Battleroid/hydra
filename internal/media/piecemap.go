package media

import (
	"io"
	"strings"
	"sync"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// The piece map (core.PieceMap) of one job: every download path records its
// pieces here, and the job's report loop sends what changed to the sink at
// most every progressInterval. A track's methods are nil-safe, so a path that
// has no track (a subtitle, an init segment) can call them anyway.

// PieceSink is optional on a Sink: it receives piece-map deltas.
type PieceSink interface {
	Pieces(*core.PieceDelta)
}

type pieceMap struct {
	mu       sync.Mutex
	tracks   []*pieceTrack
	carriers map[string]*core.CarrierShare
	order    []string // carriers in first-seen order
	seq      int64
	last     *core.PieceMap // the last map sent
}

type pieceTrack struct {
	m    *pieceMap
	name string
	unit string // bytes | seconds
	p    []pieceInfo
}

type pieceInfo struct {
	st       byte
	done     int64
	total    int64
	carrier  string
	tries    int
	from, to float64
}

func newPieceMap() *pieceMap { return &pieceMap{carriers: map[string]*core.CarrierShare{}} }

// addTrack adds a track of n pending pieces.
func (m *pieceMap) addTrack(name, unit string, n int) *pieceTrack {
	t := &pieceTrack{m: m, name: name, unit: unit, p: make([]pieceInfo, n)}
	for i := range t.p {
		t.p[i].st = core.PiecePending
	}
	m.mu.Lock()
	m.tracks = append(m.tracks, t)
	m.mu.Unlock()
	return t
}

// creditLocked adds to a carrier's share. Caller holds m.mu.
func (m *pieceMap) creditLocked(carrier string, pieces int, bytes int64) {
	if carrier == "" {
		return
	}
	c := m.carriers[carrier]
	if c == nil {
		c = &core.CarrierShare{Carrier: carrier}
		m.carriers[carrier] = c
		m.order = append(m.order, carrier)
	}
	c.Pieces += pieces
	c.Bytes += bytes
}

// span sets a piece's range: bytes [from, to] or seconds [from, to).
func (t *pieceTrack) span(i int, from, to float64, total int64) {
	if t == nil || i < 0 || i >= len(t.p) {
		return
	}
	t.m.mu.Lock()
	t.p[i].from, t.p[i].to, t.p[i].total = from, to, total
	t.m.mu.Unlock()
}

func (t *pieceTrack) with(i int, f func(p *pieceInfo, m *pieceMap)) {
	if t == nil || i < 0 || i >= len(t.p) {
		return
	}
	t.m.mu.Lock()
	f(&t.p[i], t.m)
	t.m.mu.Unlock()
}

// begin marks a try of piece i through carrier.
func (t *pieceTrack) begin(i int, carrier string) {
	t.with(i, func(p *pieceInfo, _ *pieceMap) {
		p.st, p.carrier = core.PieceActive, carrier
		p.tries++
	})
}

// add counts bytes written for piece i.
func (t *pieceTrack) add(i int, n int64) {
	t.with(i, func(p *pieceInfo, _ *pieceMap) { p.done += n })
}

// kept credits a try's bytes, kept in the output, to its carrier.
func (t *pieceTrack) kept(i int, carrier string, n int64) {
	t.with(i, func(_ *pieceInfo, m *pieceMap) { m.creditLocked(carrier, 0, n) })
}

// discard drops bytes a failed try wrote that will be written again.
func (t *pieceTrack) discard(i int, n int64) {
	t.with(i, func(p *pieceInfo, _ *pieceMap) { p.done = max(p.done-n, 0) })
}

// fail marks the piece's last try failed.
func (t *pieceTrack) fail(i int) {
	t.with(i, func(p *pieceInfo, _ *pieceMap) {
		if p.st == core.PieceActive {
			p.st = core.PieceFailed
		}
	})
}

// finish marks piece i done by carrier.
func (t *pieceTrack) finish(i int, carrier string) {
	t.with(i, func(p *pieceInfo, m *pieceMap) {
		p.st, p.carrier = core.PieceDone, carrier
		if p.total > 0 {
			p.done = p.total
		}
		m.creditLocked(carrier, 1, 0)
	})
}

// resumed marks piece i finished on disk by an earlier attempt.
func (t *pieceTrack) resumed(i int, bytes int64) {
	t.with(i, func(p *pieceInfo, m *pieceMap) {
		p.st, p.carrier, p.done = core.PieceResumed, core.CarrierDisk, bytes
		m.creditLocked(core.CarrierDisk, 1, bytes)
	})
}

// skip marks piece i as an ad break left out.
func (t *pieceTrack) skip(i int) {
	t.with(i, func(p *pieceInfo, _ *pieceMap) { p.st = core.PieceSkipped })
}

// snapshot builds the map. Caller holds m.mu.
func (m *pieceMap) snapshotLocked(final bool) *core.PieceMap {
	out := &core.PieceMap{Seq: m.seq, Final: final, Tracks: make([]core.PieceTrack, 0, len(m.tracks))}
	for _, t := range m.tracks {
		n := len(t.p)
		bucket := max((n+core.PieceMaxCells-1)/core.PieceMaxCells, 1)
		pt := core.PieceTrack{Name: t.name, Unit: t.unit, Count: n, Bucket: bucket, Counts: map[string]int{}}
		var cells strings.Builder
		states := make([]byte, 0, bucket)
		for i := 0; i < n; i += bucket {
			states = states[:0]
			for k := i; k < min(i+bucket, n); k++ {
				states = append(states, t.p[k].st)
			}
			cells.WriteByte(core.BucketCell(states))
		}
		for i, p := range t.p {
			pt.Counts[string(p.st)]++
			if p.st == core.PieceActive {
				pt.Active = append(pt.Active, core.ActivePiece{Index: i, Done: p.done, Total: p.total, Carrier: p.carrier})
			}
		}
		pt.Cells = cells.String()
		out.Tracks = append(out.Tracks, pt)
	}
	out.Carriers = make([]core.CarrierShare, 0, len(m.order))
	for _, c := range m.order {
		out.Carriers = append(out.Carriers, *m.carriers[c])
	}
	return out
}

// Snapshot is the current map.
func (m *pieceMap) Snapshot() *core.PieceMap {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last != nil {
		cp := *m.snapshotLocked(m.last.Final)
		return &cp
	}
	return m.snapshotLocked(false)
}

// next returns the delta since the last call (nil when nothing changed, or
// there are no tracks), and remembers the new map.
func (m *pieceMap) next(final bool) *core.PieceDelta {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.tracks) == 0 {
		return nil
	}
	m.seq++
	cur := m.snapshotLocked(final)
	d := core.DiffPieces(m.last, cur)
	if d == nil {
		m.seq--
		return nil
	}
	m.last = cur
	return d
}

// Piece is one piece in detail.
func (m *pieceMap) Piece(track, i int) (core.PieceInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if track < 0 || track >= len(m.tracks) || i < 0 || i >= len(m.tracks[track].p) {
		return core.PieceInfo{}, false
	}
	t := m.tracks[track]
	p := t.p[i]
	return core.PieceInfo{Track: t.name, Index: i, State: string(p.st), From: p.from, To: p.to, Unit: t.unit,
		Done: p.done, Total: p.total, Carrier: p.carrier, Tries: p.tries}, true
}

// Pieces is the job's piece map source: Snapshot and Piece, live while it
// runs and final after Run returns.
func (j *Job) Pieces() interface {
	Snapshot() *core.PieceMap
	Piece(track, i int) (core.PieceInfo, bool)
} {
	return j.pm
}

// emitPieces sends the piece delta to a sink that takes one.
func (j *Job) emitPieces(final bool) {
	ps, ok := j.sink.(PieceSink)
	if !ok {
		return
	}
	if d := j.pm.next(final); d != nil {
		ps.Pieces(d)
	}
}

// carrierOf names a pool try's carrier: the proxy's host:port, or direct.
func carrierOf(proxy string) string {
	if proxy == DirectCarrier {
		return core.CarrierDirect
	}
	return proxyAddr(proxy)
}

// writer counts what piece i writes into its place in the file.
func (t *pieceTrack) writer(w io.WriterAt, i int) io.WriterAt {
	if t == nil {
		return w
	}
	return &pieceWriter{w: w, t: t, i: i}
}

type pieceWriter struct {
	w io.WriterAt
	t *pieceTrack
	i int
}

func (w *pieceWriter) WriteAt(p []byte, off int64) (int, error) {
	n, err := w.w.WriteAt(p, off)
	if n > 0 {
		w.t.add(w.i, int64(n))
	}
	return n, err
}

// chunkWriter shows a single stream as fixed-size chunks by byte offset:
// chunks behind the write position are done, the one at it is active.
type chunkWriter struct {
	w     io.WriterAt
	t     *pieceTrack
	chunk int64
}

// streamTrack adds the track for a single stream of size bytes (<= 0: not
// known, one piece) and returns the writer that fills it in.
func (j *Job) streamTrack(w io.WriterAt, size int64) (io.WriterAt, *pieceTrack) {
	if size <= 0 {
		t := j.pm.addTrack("file", "bytes", 1)
		return t.writer(w, 0), t
	}
	const minChunk = 256 << 10
	chunk := max((size+255)/256, minChunk)
	n := int((size + chunk - 1) / chunk)
	t := j.pm.addTrack("file", "bytes", n)
	for i := range n {
		from := int64(i) * chunk
		to := min(from+chunk, size) - 1
		t.span(i, float64(from), float64(to), to-from+1)
	}
	return &chunkWriter{w: w, t: t, chunk: chunk}, t
}

func (c *chunkWriter) WriteAt(p []byte, off int64) (int, error) {
	n, err := c.w.WriteAt(p, off)
	for pos, end := off, off+int64(n); pos < end; {
		i := int(pos / c.chunk)
		next := min((int64(i)+1)*c.chunk, end)
		c.t.with(i, func(pi *pieceInfo, m *pieceMap) {
			if pi.st != core.PieceActive {
				pi.st, pi.carrier = core.PieceActive, core.CarrierDirect
				pi.tries++
			}
			pi.done += next - pos
			m.creditLocked(core.CarrierDirect, 0, next-pos)
			if pi.total > 0 && pi.done >= pi.total {
				pi.st = core.PieceDone
				m.creditLocked(core.CarrierDirect, 1, 0)
			}
		})
		pos = next
	}
	return n, err
}

// restart puts every piece back to pending (a stream that starts over from
// zero) and takes back what carrier was credited for them ("" for none).
func (t *pieceTrack) restart(carrier string) {
	if t == nil {
		return
	}
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	var bytes int64
	pieces := 0
	for i := range t.p {
		bytes += t.p[i].done
		if t.p[i].st == core.PieceDone {
			pieces++
		}
		t.p[i].st, t.p[i].done = core.PiecePending, 0
	}
	t.m.creditLocked(carrier, -pieces, -bytes)
}

// segIndex finds each kept segment's place among all the playlist's
// segments (ads included), by sequence number.
func segIndex(all, kept []hlsSegment) []int {
	if len(all) == len(kept) { // nothing left out (and DASH has no sequence numbers)
		out := make([]int, len(kept))
		for i := range out {
			out[i] = i
		}
		return out
	}
	pos := make(map[uint64]int, len(all))
	for i, s := range all {
		pos[s.Seq] = i
	}
	out := make([]int, len(kept))
	for i, s := range kept {
		k, ok := pos[s.Seq]
		if !ok {
			k = -1
		}
		out[i] = k
	}
	return out
}
