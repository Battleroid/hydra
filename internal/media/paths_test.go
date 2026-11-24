package media

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Battleroid/hls-hydra/internal/core"
)

func TestClaimPathConcurrentRename(t *testing.T) {
	dir := t.TempDir()
	const n = 24
	paths := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p, claimed, err := resolveOutputPath(Spec{OutputDir: dir, Filename: "Clip", Ext: "mp4"})
			if err == nil && !claimed {
				err = os.ErrInvalid
			}
			paths[i], errs[i] = p, err
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, p := range paths {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if seen[p] {
			t.Fatalf("two jobs claimed %s", p)
		}
		seen[p] = true
	}
	if !seen[filepath.Join(dir, "Clip.mp4")] || !seen[filepath.Join(dir, "Clip (2).mp4")] || !seen[filepath.Join(dir, "Clip (24).mp4")] {
		t.Fatalf("unexpected names: %v", listDir(t, dir))
	}
}

func TestResolveOutputPathPolicies(t *testing.T) {
	dir := t.TempDir()
	base := Spec{OutputDir: dir, Filename: "Ep 1.5 Title", Ext: "mkv"}

	p, claimed, err := resolveOutputPath(base)
	if err != nil || !claimed || p != filepath.Join(dir, "Ep 1.5 Title.mkv") {
		t.Fatalf("first: %s %v %v", p, claimed, err)
	}
	replace := base
	replace.Overwrite = core.OverwriteReplace
	if p2, claimed, err := resolveOutputPath(replace); err != nil || claimed || p2 != p {
		t.Fatalf("replace: %s %v %v", p2, claimed, err)
	}
	skip := base
	skip.Overwrite = core.OverwriteSkip
	if p3, _, err := resolveOutputPath(skip); err != errSkipExisting || p3 != p {
		t.Fatalf("skip: %s %v", p3, err)
	}
	for _, bad := range []Spec{
		{OutputDir: "relative/dir", Filename: "x"},
		{OutputDir: dir, Filename: "../escape"},
		{OutputDir: dir, Filename: `a\b`},
	} {
		if _, _, err := resolveOutputPath(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if p, _, _ := resolveOutputPath(Spec{OutputDir: dir, Filename: "  ", Kind: core.KindDirect, URL: "http://h/a/file.webm?x=1"}); filepath.Base(p) != "video.webm" {
		t.Errorf("fallback name %s", p)
	}
}

func TestSanitizeName(t *testing.T) {
	long := strings.Repeat("é", 120) // 240 bytes
	cases := map[string]string{
		`a<b>c:d"e|f?g*h`: "a b c d e f g h",
		"..hidden..":      "hidden",
		"con":             "_con",
		"tab\tname\x00":   "tabname",
		"":                "video",
	}
	for in, want := range cases {
		if got := SanitizeName(in); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	got := SanitizeName(long)
	if len(got) > maxComponentBytes || !utf8.ValidString(got) {
		t.Errorf("truncation broke UTF-8 or length: %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if parts := SplitRelPath(`Shows/../a\b/./c:d`); strings.Join(parts, "|") != "Shows|a|b|c d" {
		t.Errorf("SplitRelPath = %v", parts)
	}
}

func TestSweepStaleWorkDirs(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "Shows", "A", ".hydra-old")
	fresh := filepath.Join(root, "Shows", ".hydra-new")
	for _, d := range []string{stale, fresh} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "video.part"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{filepath.Join(stale, "video.part"), stale} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	SweepStaleWorkDirs(root)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale work dir survived")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh work dir removed")
	}
}
