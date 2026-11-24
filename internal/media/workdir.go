package media

// Per-job work folders live beside the output file, not in a temp dir: the
// space comes from the library's filesystem, and the final move of a direct
// download is an instant rename.
//
// A job that is killed mid-way leaves its folder behind, so starting a job
// also sweeps up stale siblings (never one still in use), and the server can
// sweep the whole library with SweepStaleWorkDirs at startup.

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	workPrefix = ".hydra-"
	staleAfter = 24 * time.Hour
)

var (
	workMu     sync.Mutex
	activeWork = map[string]bool{}
)

// makeWorkDir creates the job's hidden scratch folder beside outPath.
func makeWorkDir(outPath, jobID string) (string, error) {
	parent := filepath.Dir(outPath)
	dir := filepath.Join(parent, workPrefix+SanitizeName(jobID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create a work folder beside the output: %w", err)
	}
	workMu.Lock()
	activeWork[dir] = true
	workMu.Unlock()

	sweepDir(parent)
	return dir, nil
}

// releaseWorkDir deletes a job's work folder once it is finished with.
func releaseWorkDir(dir string) {
	if dir == "" {
		return
	}
	_ = os.RemoveAll(dir)
	workMu.Lock()
	delete(activeWork, dir)
	workMu.Unlock()
}

// sweepDir removes abandoned work folders directly inside parent.
func sweepDir(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), workPrefix) {
			removeIfStale(filepath.Join(parent, e.Name()))
		}
	}
}

// removeIfStale removes dir when no job in this process owns it and nothing
// inside has been written for a day, so a job paused overnight, or running in
// another process, is left alone.
func removeIfStale(dir string) {
	workMu.Lock()
	owned := activeWork[dir]
	workMu.Unlock()
	if owned || newestWrite(dir).After(time.Now().Add(-staleAfter)) {
		return
	}
	_ = os.RemoveAll(dir)
}

// SweepStaleWorkDirs walks root and removes abandoned .hydra-* work folders
// older than 24h. Folders owned by running jobs are kept.
func SweepStaleWorkDirs(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if p != root && strings.HasPrefix(d.Name(), workPrefix) {
			removeIfStale(p)
			return fs.SkipDir
		}
		return nil
	})
}

func newestWrite(dir string) time.Time {
	var newest time.Time
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

// detachWorkDir keeps a job's work folder on disk for its next attempt but
// lets the stale sweep have it again (after 24h without writes).
func detachWorkDir(dir string) {
	if dir == "" {
		return
	}
	workMu.Lock()
	delete(activeWork, dir)
	workMu.Unlock()
}

// DiscardWorkDir removes the work folder a failed job left beside its output
// for resuming (outputDir is the folder the output goes in). It is for jobs
// that will not run again (deleted); a running job's folder is left alone.
func DiscardWorkDir(outputDir, jobID string) {
	dir := filepath.Join(outputDir, workPrefix+SanitizeName(jobID))
	workMu.Lock()
	owned := activeWork[dir]
	workMu.Unlock()
	if !owned {
		_ = os.RemoveAll(dir)
	}
}
