package media

// Resuming. A job whose Run fails with a retryable error keeps its work
// folder (job.go), and the next Run with the same job id picks up there:
//
//   - A spread direct download records its finished byte-range parts in
//     parts.json: the URL path (no query: signed tokens change between
//     resolves), the file size and the part size. A later Run whose URL path
//     and size match skips the finished parts and keeps their bytes; any
//     mismatch starts over.
//   - A segment run (HLS/DASH, any mode) records in <file>.state how many
//     segments are in the file and where the last one ended, keyed by the
//     segment URL paths and byte ranges. A later Run with the same key cuts
//     the file there and continues with the next segment.
//
// State files are written to a temporary name and renamed, so a crash leaves
// the old state, never a torn one; the data a state names is synced first.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

const partsFile = "parts.json"

// partsState is a spread direct download's progress.
type partsState struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	PartSize int64  `json:"partSize"`
	Done     []bool `json:"done"`
}

func (s *partsState) parts() int { return int((s.Size + s.PartSize - 1) / s.PartSize) }

// doneBytes is how much of the file the finished parts hold.
func (s *partsState) doneBytes() (n int64, parts int) {
	for i, d := range s.Done {
		if d {
			start := int64(i) * s.PartSize
			n += min(start+s.PartSize, s.Size) - start
			parts++
		}
	}
	return n, parts
}

// loadParts returns the recorded progress for this URL path and size, or
// nil when there is none or it is for something else.
func loadParts(dir, urlPath string, size int64, dataFile string) *partsState {
	var s partsState
	if !readState(filepath.Join(dir, partsFile), &s) {
		return nil
	}
	if s.Path != urlPath || s.Size != size || s.PartSize <= 0 || len(s.Done) != s.parts() {
		return nil
	}
	if fi, err := os.Stat(dataFile); err != nil || fi.Size() != size {
		return nil
	}
	return &s
}

func (s *partsState) save(dir string) error { return writeState(filepath.Join(dir, partsFile), s) }

// runState is a segment run's progress.
type runState struct {
	Key    string `json:"key"`
	Done   int    `json:"done"`   // segments in the file
	Offset int64  `json:"offset"` // where the last one ends
}

// runKey identifies a run by its init and segment URL paths and ranges.
func runKey(run []hlsSegment) string {
	h := sha256.New()
	if in := run[0].Init; in != nil {
		h.Write([]byte("init " + urlPath(in.URL) + " " + in.ByteRange + "\n"))
	}
	for _, s := range run {
		h.Write([]byte(urlPath(s.URL) + " " + s.ByteRange + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func loadRun(dest, key string) *runState {
	var s runState
	if !readState(dest+".state", &s) || s.Key != key || s.Done < 0 || s.Offset < 0 {
		return nil
	}
	if fi, err := os.Stat(dest); err != nil || fi.Size() < s.Offset {
		return nil
	}
	return &s
}

func (s *runState) save(dest string) error { return writeState(dest+".state", s) }

func readState(p string, v any) bool {
	b, err := os.ReadFile(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

func writeState(p string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// hasProgress reports whether dir holds resume state worth keeping.
func hasProgress(dir string) bool {
	if dir == "" {
		return false
	}
	var ps partsState
	if readState(filepath.Join(dir, partsFile), &ps) && slices.Contains(ps.Done, true) {
		return true
	}
	m, _ := filepath.Glob(filepath.Join(dir, "*.state"))
	return len(m) > 0
}
