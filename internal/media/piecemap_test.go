package media

import (
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
)

func TestPieceMapBucketsAndShares(t *testing.T) {
	m := newPieceMap()
	big := m.addTrack("video", "seconds", 4500) // more than PieceMaxCells: 3 pieces per cell
	for i := range 3 {
		big.finish(i, "direct")
	}
	big.begin(4, "203.0.113.1:80")
	big.add(4, 100)
	big.kept(0, "direct", 1000)
	small := m.addTrack("file", "bytes", 4)
	small.span(1, 100, 199, 100)
	small.resumed(0, 100)
	small.begin(1, "203.0.113.1:80")
	small.add(1, 40)
	small.begin(2, "direct")
	small.fail(2)
	var nilTrack *pieceTrack
	nilTrack.begin(0, "x") // nil-safe
	nilTrack.finish(0, "x")

	s := m.Snapshot()
	v, f := s.Tracks[0], s.Tracks[1]
	if v.Bucket != 3 || len(v.Cells) != 1500 || v.Cells[0] != 'd' || v.Cells[1] != 'a' || v.Cells[2] != '.' {
		t.Fatalf("bucketed track: bucket %d, %d cells, %q", v.Bucket, len(v.Cells), v.Cells[:3])
	}
	if v.Counts["d"] != 3 || v.Counts["a"] != 1 || v.Counts["."] != 4496 {
		t.Fatalf("counts %v", v.Counts)
	}
	if f.Cells != "raf." || len(f.Active) != 1 || f.Active[0].Done != 40 || f.Active[0].Total != 100 || f.Active[0].Carrier != "203.0.113.1:80" {
		t.Fatalf("file track %+v", f)
	}
	shares := map[string]core.CarrierShare{}
	for _, c := range s.Carriers {
		shares[c.Carrier] = c
	}
	if shares["direct"].Bytes != 1000 || shares["direct"].Pieces != 3 || shares[core.CarrierDisk].Bytes != 100 {
		t.Fatalf("shares %+v", s.Carriers)
	}
	p, ok := m.Piece(1, 1)
	if !ok || p.From != 100 || p.To != 199 || p.Tries != 1 || p.State != "a" {
		t.Fatalf("piece %+v", p)
	}
	// Deltas: the first resets, the next carries only the change.
	if d := m.next(false); d == nil || !d.Reset {
		t.Fatalf("first delta %+v", d)
	}
	if d := m.next(false); d != nil {
		t.Fatalf("nothing changed, delta %+v", d)
	}
	small.finish(1, "203.0.113.1:80")
	d := m.next(true)
	if d == nil || d.Reset || !d.Final || len(d.Tracks) != 1 || d.Tracks[0].Track != 1 {
		t.Fatalf("delta %+v", d)
	}
}

func TestSegmentTrackMarksAds(t *testing.T) {
	j := NewJob("x", Spec{}, nil)
	all := []hlsSegment{{Seq: 10, Duration: 4}, {Seq: 11, Ad: true, Start: 4, Duration: 4}, {Seq: 12, Start: 8, Duration: 4}}
	kept := []hlsSegment{all[0], all[2]}
	out := j.segmentTrack("video", all, kept)
	if out[0].pi != 0 || out[1].pi != 2 || out[1].pt == nil {
		t.Fatalf("kept segments %+v", out)
	}
	s := j.pm.Snapshot()
	if s.Tracks[0].Cells != ".s." || s.Tracks[0].Unit != "seconds" {
		t.Fatalf("track %+v", s.Tracks[0])
	}
	if p, _ := j.pm.Piece(0, 2); p.From != 8 || p.To != 12 {
		t.Fatalf("segment time %+v", p)
	}
}
