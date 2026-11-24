package core

// The piece map: how a multi-piece download is going, piece by piece, like a
// torrent client's. A piece is a byte-range part of a file, or an HLS/DASH
// segment (video and audio are separate tracks). The map is sent whole once
// (GET .../pieces) and then as deltas over the event stream; each delta
// names the sequence number it applies to, and a client whose number differs
// fetches the whole map again.

// Piece states, one character per piece (or per cell, see PieceTrack.Bucket).
const (
	PiecePending  = '.'
	PieceActive   = 'a'
	PieceDone     = 'd'
	PieceFailed   = 'f' // the last try failed; it is waiting for, or on, another
	PieceSkipped  = 's' // an ad break left out
	PieceResumed  = 'r' // finished by an earlier attempt, kept on disk
	PieceMaxCells = 2000
)

// Carriers that are not a pool proxy.
const (
	CarrierDirect = "direct" // the job's own route
	CarrierDisk   = "disk"   // resumed from an earlier attempt
)

// PieceMap is a download's pieces.
type PieceMap struct {
	Seq      int64          `json:"seq"`
	Final    bool           `json:"final,omitempty"` // the download ended; no more deltas
	Tracks   []PieceTrack   `json:"tracks"`
	Carriers []CarrierShare `json:"carriers"`
}

// PieceTrack is one file or one track's segments.
type PieceTrack struct {
	Name   string         `json:"name"`   // file | video | audio
	Unit   string         `json:"unit"`   // bytes (ranges) | seconds (segments)
	Count  int            `json:"count"`  // pieces
	Bucket int            `json:"bucket"` // pieces per cell: 1, or more past PieceMaxCells
	Cells  string         `json:"cells"`  // one state character per cell
	Counts map[string]int `json:"counts"` // pieces by state character
	Active []ActivePiece  `json:"active,omitempty"`
}

// ActivePiece is a piece in flight.
type ActivePiece struct {
	Index   int    `json:"i"`
	Done    int64  `json:"done"`
	Total   int64  `json:"total,omitempty"` // 0: not known (a segment)
	Carrier string `json:"carrier"`
}

// CarrierShare is what one carrier (a pool proxy's host:port, direct, or
// disk) delivered: the pieces it finished and the bytes of the output it
// wrote, including partial bytes a later try resumed from.
type CarrierShare struct {
	Carrier string `json:"carrier"`
	Pieces  int    `json:"pieces"`
	Bytes   int64  `json:"bytes"`
}

// PieceInfo is one piece in detail, for a tooltip.
type PieceInfo struct {
	Track   string  `json:"track"`
	Index   int     `json:"i"`
	State   string  `json:"state"`
	From    float64 `json:"from"` // byte offset or seconds
	To      float64 `json:"to"`   // inclusive end byte, or end second
	Unit    string  `json:"unit"`
	Done    int64   `json:"done"`
	Total   int64   `json:"total,omitempty"`
	Carrier string  `json:"carrier,omitempty"`
	Tries   int     `json:"tries"`
}

// PieceDelta turns the map of sequence Base into Seq. Reset means the
// client must fetch the whole map (tracks were added).
type PieceDelta struct {
	Seq      int64          `json:"seq"`
	Base     int64          `json:"base"`
	Reset    bool           `json:"reset,omitempty"`
	Final    bool           `json:"final,omitempty"`
	Tracks   []TrackDelta   `json:"tracks,omitempty"`
	Carriers []CarrierShare `json:"carriers"`
}

// TrackDelta is one track's changes: C alternates a cell index and its new
// state character; Active and Counts are replaced whole.
type TrackDelta struct {
	Track  int            `json:"t"`
	C      []int          `json:"c,omitempty"`
	Active []ActivePiece  `json:"active"`
	Counts map[string]int `json:"counts"`
}

// DiffPieces is the delta from prev to cur (cur.Seq must be newer). It is
// nil when nothing changed. A change in the tracks' shape is a Reset.
func DiffPieces(prev, cur *PieceMap) *PieceDelta {
	d := &PieceDelta{Seq: cur.Seq, Final: cur.Final, Carriers: cur.Carriers}
	if prev == nil {
		d.Reset = true
		return d
	}
	d.Base = prev.Seq
	if len(prev.Tracks) != len(cur.Tracks) {
		d.Reset = true
		return d
	}
	changed := cur.Final != prev.Final || !sameShares(prev.Carriers, cur.Carriers)
	for i := range cur.Tracks {
		a, b := prev.Tracks[i], cur.Tracks[i]
		if a.Count != b.Count || a.Bucket != b.Bucket || len(a.Cells) != len(b.Cells) || a.Name != b.Name {
			d.Reset = true
			return d
		}
		td := TrackDelta{Track: i, Active: b.Active, Counts: b.Counts}
		for k := 0; k < len(b.Cells); k++ {
			if a.Cells[k] != b.Cells[k] {
				td.C = append(td.C, k, int(b.Cells[k]))
			}
		}
		if len(td.C) > 0 || !sameActive(a.Active, b.Active) {
			d.Tracks = append(d.Tracks, td)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return d
}

// ApplyPieces applies d to m (whose Seq must be d.Base) in place and says
// whether it could. A Reset delta cannot be applied.
func ApplyPieces(m *PieceMap, d *PieceDelta) bool {
	if d.Reset || m.Seq != d.Base {
		return false
	}
	for _, td := range d.Tracks {
		if td.Track < 0 || td.Track >= len(m.Tracks) {
			return false
		}
		t := &m.Tracks[td.Track]
		cells := []byte(t.Cells)
		for k := 0; k+1 < len(td.C); k += 2 {
			if td.C[k] < 0 || td.C[k] >= len(cells) {
				return false
			}
			cells[td.C[k]] = byte(td.C[k+1])
		}
		t.Cells, t.Active, t.Counts = string(cells), td.Active, td.Counts
	}
	m.Seq, m.Final, m.Carriers = d.Seq, d.Final, d.Carriers
	return true
}

func sameShares(a, b []CarrierShare) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameActive(a, b []ActivePiece) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// BucketCell is the state a cell shows for the pieces in it: failed if any
// failed, else active if any is in flight, else pending if any waits, else
// the finished state they share (done, if they differ).
func BucketCell(states []byte) byte {
	var has [256]bool
	for _, s := range states {
		has[s] = true
	}
	switch {
	case has[PieceFailed]:
		return PieceFailed
	case has[PieceActive]:
		return PieceActive
	case has[PiecePending]:
		return PiecePending
	}
	n := 0
	var only byte
	for _, s := range []byte{PieceDone, PieceResumed, PieceSkipped} {
		if has[s] {
			n++
			only = s
		}
	}
	if n == 1 {
		return only
	}
	return PieceDone
}
