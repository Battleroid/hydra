package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func pmap(seq int64, cells ...string) *PieceMap {
	m := &PieceMap{Seq: seq}
	for i, c := range cells {
		m.Tracks = append(m.Tracks, PieceTrack{Name: []string{"video", "audio"}[i%2], Count: len(c), Bucket: 1, Cells: c, Counts: map[string]int{}})
	}
	return m
}

func TestDiffAndApplyPieces(t *testing.T) {
	a := pmap(1, "....", "..")
	b := pmap(2, "da..", "..")
	b.Tracks[0].Active = []ActivePiece{{Index: 1, Done: 10, Total: 100, Carrier: "1.2.3.4:80"}}
	b.Carriers = []CarrierShare{{Carrier: "direct", Pieces: 1, Bytes: 5}}
	d := DiffPieces(a, b)
	if d == nil || d.Reset || d.Base != 1 || d.Seq != 2 || len(d.Tracks) != 1 || d.Tracks[0].Track != 0 {
		t.Fatalf("delta %+v", d)
	}
	if got := d.Tracks[0].C; len(got) != 4 || got[0] != 0 || got[1] != 'd' || got[2] != 1 || got[3] != 'a' {
		t.Fatalf("changes %v", got)
	}
	// Through JSON, as the browser gets it.
	raw, _ := json.Marshal(d)
	var back PieceDelta
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !ApplyPieces(a, &back) || a.Tracks[0].Cells != "da.." || a.Seq != 2 || len(a.Tracks[0].Active) != 1 || a.Carriers[0].Bytes != 5 {
		t.Fatalf("applied %+v", a)
	}
	if ApplyPieces(a, &back) {
		t.Fatal("a delta applied twice (seq gap not caught)")
	}
	if DiffPieces(b, pmap(3, "da..", "..")) == nil {
		t.Fatal("dropped active pieces are a change")
	}
	same := pmap(3, "da..", "..")
	same.Tracks[0].Active, same.Carriers = b.Tracks[0].Active, b.Carriers
	if d := DiffPieces(b, same); d != nil {
		t.Fatalf("no change, delta %+v", d)
	}
	if d := DiffPieces(b, pmap(3, "da..", "..", "...")); d == nil || !d.Reset {
		t.Fatalf("a new track must reset: %+v", d)
	}
	if d := DiffPieces(nil, b); d == nil || !d.Reset {
		t.Fatal("the first delta must reset")
	}
}

func TestBucketCell(t *testing.T) {
	for in, want := range map[string]byte{
		"ddd": PieceDone, "ddf": PieceFailed, "d.a": PieceActive, "dd.": PiecePending,
		"rrr": PieceResumed, "sss": PieceSkipped, "drs": PieceDone, "": PieceDone,
	} {
		if got := BucketCell([]byte(in)); got != want {
			t.Errorf("%q: %c, want %c", in, got, want)
		}
	}
	if !strings.ContainsRune(".adfsr", PieceResumed) {
		t.Fatal("state set")
	}
}
