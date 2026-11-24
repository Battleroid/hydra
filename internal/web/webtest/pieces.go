package webtest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// PieceSource is a job's piece map (queue.PieceMaps).
type PieceSource interface {
	Snapshot() *core.PieceMap
	Piece(track, i int) (core.PieceInfo, bool)
}

// SetPieces gives a job a piece map source (nil removes it).
func (j *Jobs) SetPieces(id string, src PieceSource) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pieces == nil {
		j.pieces = map[string]PieceSource{}
	}
	if src == nil {
		delete(j.pieces, id)
		return
	}
	j.pieces[id] = src
}

// Pieces implements web.JobPieces.
func (j *Jobs) Pieces(_ context.Context, id string) (*core.PieceMap, error) {
	j.mu.Lock()
	src := j.pieces[id]
	j.mu.Unlock()
	if src == nil {
		return nil, core.ErrNotFound
	}
	return src.Snapshot(), nil
}

// Piece implements web.JobPieces.
func (j *Jobs) Piece(_ context.Context, id string, track, i int) (*core.PieceInfo, error) {
	j.mu.Lock()
	src := j.pieces[id]
	j.mu.Unlock()
	if src == nil {
		return nil, core.ErrNotFound
	}
	p, ok := src.Piece(track, i)
	if !ok {
		return nil, core.ErrNotFound
	}
	return &p, nil
}

// SimTrack describes a simulated track.
type SimTrack struct {
	Name    string
	Unit    string // bytes | seconds
	Count   int
	Size    int64   // bytes per piece (bytes)
	Seconds float64 // per piece (seconds)
	Ads     []int   // pieces skipped as ads
	Resumed int     // the first N pieces are on disk already
}

// PieceSim is a moving piece map for the demo and tests: carriers take
// pieces, fill them, sometimes fail, and finish them.
type PieceSim struct {
	mu       sync.Mutex
	rng      *rand.Rand
	tracks   []SimTrack
	p        [][]core.PieceInfo
	carriers []string
	speed    map[string]float64 // bytes per step
	failRate map[string]float64
	seq      int64
	last     *core.PieceMap
	final    bool
	width    int
}

// NewPieceSim builds a simulation over the carriers (pool proxies' host:port
// and "direct"), width pieces in flight at once.
func NewPieceSim(seed uint64, width int, carriers []string, tracks ...SimTrack) *PieceSim {
	s := &PieceSim{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b9)), tracks: tracks, carriers: carriers, width: width,
		speed: map[string]float64{}, failRate: map[string]float64{}}
	for i, c := range carriers {
		s.speed[c] = 0.08 + 0.25*s.rng.Float64()
		s.failRate[c] = 0.01
		if i == len(carriers)-1 && len(carriers) > 2 {
			s.failRate[c] = 0.15 // one flaky proxy
		}
	}
	for _, t := range tracks {
		ps := make([]core.PieceInfo, t.Count)
		for i := range ps {
			p := core.PieceInfo{Track: t.Name, Index: i, State: string(rune(core.PiecePending)), Unit: t.Unit}
			if t.Unit == "seconds" {
				p.From, p.To = float64(i)*t.Seconds, float64(i+1)*t.Seconds
			} else {
				p.From, p.To, p.Total = float64(int64(i)*t.Size), float64(int64(i+1)*t.Size-1), t.Size
			}
			if i < t.Resumed {
				p.State, p.Carrier, p.Done = string(rune(core.PieceResumed)), core.CarrierDisk, t.Size
			}
			ps[i] = p
		}
		for _, a := range t.Ads {
			if a < len(ps) {
				ps[a].State = string(rune(core.PieceSkipped))
			}
		}
		s.p = append(s.p, ps)
	}
	return s
}

// Step moves the simulation on and returns the delta (nil: no change).
func (s *PieceSim) Step() *core.PieceDelta {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.final {
		return nil
	}
	inflight := 0
	busy := map[string]int{}
	for ti, ps := range s.p {
		for i := range ps {
			p := &ps[i]
			if p.State != "a" {
				continue
			}
			inflight++
			busy[p.Carrier]++
			size := s.tracks[ti].Size
			if size <= 0 {
				size = 1 << 20
			}
			if s.rng.Float64() < s.failRate[p.Carrier]/4 {
				p.State = "f"
				continue
			}
			p.Done += int64(float64(size) * s.speed[p.Carrier] * (0.5 + s.rng.Float64()))
			if p.Done >= size {
				p.Done, p.State = size, "d"
				if s.tracks[ti].Unit == "seconds" {
					p.Total = size
				}
			}
		}
	}
	// Start pieces: failed ones first (another carrier), then pending ones, in order.
	for ti := range s.p {
		for i := range s.p[ti] {
			if inflight >= s.width {
				break
			}
			p := &s.p[ti][i]
			if p.State != "." && p.State != "f" {
				continue
			}
			c := s.carriers[s.rng.IntN(len(s.carriers))]
			if p.State == "f" && len(s.carriers) > 1 {
				for c == p.Carrier {
					c = s.carriers[s.rng.IntN(len(s.carriers))]
				}
				p.Done = 0
			}
			p.State, p.Carrier = "a", c
			p.Tries++
			inflight++
		}
		if inflight >= s.width {
			break
		}
	}
	s.final = inflight == 0
	return s.nextLocked()
}

func (s *PieceSim) nextLocked() *core.PieceDelta {
	s.seq++
	cur := s.snapshotLocked()
	d := core.DiffPieces(s.last, cur)
	if d == nil {
		s.seq--
		return nil
	}
	s.last = cur
	return d
}

func (s *PieceSim) snapshotLocked() *core.PieceMap {
	m := &core.PieceMap{Seq: s.seq, Final: s.final}
	shares := map[string]*core.CarrierShare{}
	var order []string
	for ti, ps := range s.p {
		t := s.tracks[ti]
		bucket := max((len(ps)+core.PieceMaxCells-1)/core.PieceMaxCells, 1)
		pt := core.PieceTrack{Name: t.Name, Unit: t.Unit, Count: len(ps), Bucket: bucket, Counts: map[string]int{}}
		var cells strings.Builder
		for i := 0; i < len(ps); i += bucket {
			var st []byte
			for k := i; k < min(i+bucket, len(ps)); k++ {
				st = append(st, ps[k].State[0])
			}
			cells.WriteByte(core.BucketCell(st))
		}
		pt.Cells = cells.String()
		for i, p := range ps {
			pt.Counts[p.State]++
			if p.State == "a" {
				total := p.Total
				if t.Unit == "seconds" {
					total = 0
				}
				pt.Active = append(pt.Active, core.ActivePiece{Index: i, Done: p.Done, Total: total, Carrier: p.Carrier})
			}
			if p.State == "d" || p.State == "r" {
				sh := shares[p.Carrier]
				if sh == nil {
					sh = &core.CarrierShare{Carrier: p.Carrier}
					shares[p.Carrier] = sh
					order = append(order, p.Carrier)
				}
				sh.Pieces++
				sh.Bytes += p.Done
			}
		}
		m.Tracks = append(m.Tracks, pt)
	}
	for _, c := range order {
		m.Carriers = append(m.Carriers, *shares[c])
	}
	return m
}

// Snapshot implements PieceSource.
func (s *PieceSim) Snapshot() *core.PieceMap {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// Piece implements PieceSource.
func (s *PieceSim) Piece(track, i int) (core.PieceInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if track < 0 || track >= len(s.p) || i < 0 || i >= len(s.p[track]) {
		return core.PieceInfo{}, false
	}
	return s.p[track][i], true
}

// Done reports whether every piece finished.
func (s *PieceSim) Done() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.final }

// SimCarriers names n fake pool proxies plus direct.
func SimCarriers(n int) []string {
	out := make([]string, 0, n+1)
	for i := range n {
		out = append(out, fmt.Sprintf("203.0.113.%d:%d", 10+i, 8080+i))
	}
	return append(out, core.CarrierDirect)
}
