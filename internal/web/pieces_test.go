package web_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web/webtest"
)

func TestJobPiecesEndpoints(t *testing.T) {
	e := newEnv(t)
	j := e.seedJob("Spread clip", core.StatusDownloading)
	sim := webtest.NewPieceSim(1, 4, webtest.SimCarriers(2), webtest.SimTrack{Name: "file", Unit: "bytes", Count: 12, Size: 1 << 20, Resumed: 2})
	e.jobs.SetPieces(j.ID, sim)
	sim.Step()

	if res, _ := e.get("/jobs/"+j.ID+"/pieces", nil); res.StatusCode != 303 {
		t.Fatalf("no session: %d", res.StatusCode)
	}
	e.login()
	res, body := e.get("/jobs/"+j.ID+"/pieces", nil)
	if res.StatusCode != 200 {
		t.Fatalf("GET pieces: %d %s", res.StatusCode, body)
	}
	var m core.PieceMap
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Tracks) != 1 || m.Tracks[0].Count != 12 || m.Tracks[0].Cells[:2] != "rr" || len(m.Tracks[0].Active) != 4 || m.Seq != 1 {
		t.Fatalf("map %+v", m)
	}
	res, body = e.get("/jobs/"+j.ID+"/pieces?track=0&piece=1", nil)
	var p core.PieceInfo
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &p) != nil || p.Carrier != core.CarrierDisk || p.To != float64(2<<20-1) {
		t.Fatalf("piece: %d %s", res.StatusCode, body)
	}
	if res, _ := e.get("/jobs/"+j.ID+"/pieces?track=0&piece=99", nil); res.StatusCode != 404 {
		t.Fatalf("out of range: %d", res.StatusCode)
	}
	if res, _ := e.get("/jobs/"+j.ID+"/pieces?track=x&piece=1", nil); res.StatusCode != 400 {
		t.Fatalf("bad query: %d", res.StatusCode)
	}
	other := e.seedJob("No map", core.StatusQueued)
	if res, _ := e.get("/jobs/"+other.ID+"/pieces", nil); res.StatusCode != 404 {
		t.Fatalf("job without a map: %d", res.StatusCode)
	}
	if res, body := e.api("GET", "/api/v1/jobs/"+j.ID+"/pieces", "", nil); res.StatusCode != 200 || !strings.Contains(body, `"cells":"rr`) {
		t.Fatalf("API: %d %s", res.StatusCode, body)
	}
	// The job page carries the panel for the script to fill.
	_, page := e.get("/jobs/"+j.ID, nil)
	mustContain(t, "job page", page, `data-pieces hidden`, `data-pieces-tracks`, `data-count="d"`, `id="pieces-summary" aria-live="polite"`)
}

func TestPieceSimDeltasAndBucketing(t *testing.T) {
	e := newEnv(t)
	e.login()
	j := e.seedJob("Live", core.StatusDownloading)
	sim := webtest.NewPieceSim(2, 2, webtest.SimCarriers(1), webtest.SimTrack{Name: "video", Unit: "seconds", Count: 3000, Seconds: 2})
	d := sim.Step()
	if d == nil || !d.Reset {
		t.Fatalf("first delta %+v", d)
	}
	d2 := sim.Step()
	if d2 == nil || d2.Base != d.Seq {
		t.Fatalf("second delta %+v", d2)
	}
	snap := sim.Snapshot()
	if snap.Tracks[0].Bucket != 2 || len(snap.Tracks[0].Cells) != 1500 {
		t.Fatalf("bucketing %+v", snap.Tracks[0].Bucket)
	}
	raw, _ := json.Marshal(core.Event{Type: "pieces", JobID: j.ID, Pieces: d2})
	if !strings.Contains(string(raw), `"pieces":{"seq":2,"base":1`) {
		t.Fatalf("event JSON %s", raw)
	}
}
