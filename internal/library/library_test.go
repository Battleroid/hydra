package library

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

var _ web.Library = (*FS)(nil)

func put(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newLib(t *testing.T) (*FS, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "lib")
	f, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	return f, f.Root()
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestListHidesAndSorts(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(root, "b.mp4"), "bb")
	put(t, filepath.Join(root, "A.mp4"), "a")
	put(t, filepath.Join(root, "zdir", "x.mp4"), "x")
	put(t, filepath.Join(root, ".hidden"), "h")
	put(t, filepath.Join(root, ".hydra-work", "job1.part"), "p")
	put(t, filepath.Join(root, "zdir", ".DS_Store"), "")

	got, err := f.List("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got {
		names = append(names, e.Name)
	}
	if want := []string{"zdir", "A.mp4", "b.mp4"}; !equal(names, want) {
		t.Fatalf("names=%v want %v", names, want)
	}
	if !got[0].Dir || got[1].Size != 1 || got[1].Path != "A.mp4" {
		t.Fatalf("%+v", got)
	}
	sub, err := f.List("zdir")
	if err != nil || len(sub) != 1 || sub[0].Path != "zdir/x.mp4" {
		t.Fatalf("%+v %v", sub, err)
	}
	for _, rel := range []string{".hydra-work", ".hydra-work/job1.part", "zdir/.hydra-x"} {
		if _, err := f.List(rel); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("List(%q) err=%v", rel, err)
		}
	}
	if _, err := f.List("nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func equal(a, b []string) bool {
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

func TestRejectedPaths(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(filepath.Dir(root), "secret.txt"), "secret")
	for _, rel := range []string{"..", "../secret.txt", "a/../../secret.txt", "/etc/passwd", "/", `..\secret.txt`, "a\x00b", "x/.."} {
		if _, err := f.Stat(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Stat(%q) err=%v", rel, err)
		}
		if _, _, err := f.Open(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Open(%q) err=%v", rel, err)
		}
		if _, err := f.List(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("List(%q) err=%v", rel, err)
		}
		if err := f.Remove(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Remove(%q) err=%v", rel, err)
		}
		if err := f.Move(rel, "ok"); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Move(%q,ok) err=%v", rel, err)
		}
	}
	put(t, filepath.Join(root, "ok"), "x")
	if err := f.Move("ok", "../escaped"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("Move to ..: %v", err)
	}
	if err := f.Move("ok", "/abs"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("Move to abs: %v", err)
	}
}

func TestSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on windows")
	}
	f, root := newLib(t)
	outside := filepath.Join(filepath.Dir(root), "outside")
	put(t, filepath.Join(outside, "secret.txt"), "secret")
	put(t, filepath.Join(root, "real", "ok.txt"), "ok")
	symlinkOrSkip(t, outside, filepath.Join(root, "escdir"))
	symlinkOrSkip(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "escfile"))
	symlinkOrSkip(t, filepath.Join(root, "real"), filepath.Join(root, "gooddir"))
	symlinkOrSkip(t, "../../outside", filepath.Join(root, "real", "up"))

	// Escapes via a symlinked directory in the middle or at the leaf.
	for _, rel := range []string{"escdir", "escdir/secret.txt", "escfile", "real/up", "real/up/secret.txt"} {
		if _, err := f.Stat(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Stat(%q) err=%v", rel, err)
		}
		if _, _, err := f.Open(rel); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("Open(%q) err=%v", rel, err)
		}
	}
	// Writes through an escaping parent are refused, and nothing is created.
	put(t, filepath.Join(root, "mine.txt"), "m")
	if err := f.Move("mine.txt", "escdir/stolen.txt"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("Move through escaping link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "stolen.txt")); err == nil {
		t.Error("file landed outside the root")
	}
	if err := f.Move("mine.txt", "escdir/new/deeper.txt"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("Move through escaping link + new dirs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("directories were created outside the root")
	}
	if err := f.Remove("escdir/secret.txt"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("Remove through link: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(b) != "secret" {
		t.Error("outside file was touched")
	}

	// Listing hides escaping links but shows safe ones.
	got, err := f.List("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got {
		names = append(names, e.Name)
	}
	if want := []string{"gooddir", "real", "mine.txt"}; !equal(names, want) {
		t.Fatalf("names=%v want %v", names, want)
	}
	// A link that stays inside works.
	if e, err := f.Stat("gooddir/ok.txt"); err != nil || e.Size != 2 {
		t.Fatalf("%+v %v", e, err)
	}
	// Removing a link removes the link, not its target.
	if err := f.Remove("escfile"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatal("target was deleted")
	}
}

func TestOpenAndStat(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(root, "d", "v.mp4"), "0123456789")
	rc, e, err := f.Open("d/v.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if e.Name != "v.mp4" || e.Path != "d/v.mp4" || e.Size != 10 || e.Dir {
		t.Fatalf("%+v", e)
	}
	if _, err := rc.Seek(5, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "56789" {
		t.Fatalf("%q", b)
	}
	if _, _, err := f.Open("d"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("open dir: %v", err)
	}
	if _, _, err := f.Open("d/none"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("open missing: %v", err)
	}
	d, err := f.Stat("d/")
	if err != nil || !d.Dir || d.Name != "d" || d.Path != "d" {
		t.Fatalf("%+v %v", d, err)
	}
	r, err := f.Stat("")
	if err != nil || !r.Dir || r.Path != "" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, _, err := f.Open(".hydra-x/file"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("work dir: %v", err)
	}
}

func TestMove(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(root, "a.mp4"), "A")
	put(t, filepath.Join(root, "b.mp4"), "B")
	put(t, filepath.Join(root, "dir", "c.mp4"), "C")

	// Creates parents.
	if err := f.Move("a.mp4", "x/y/z/a.mp4"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "x", "y", "z", "a.mp4")); string(b) != "A" {
		t.Fatal("not moved")
	}
	// Refuses to overwrite a file, a directory, or itself, and leaves both intact.
	for _, tc := range [][2]string{{"b.mp4", "x/y/z/a.mp4"}, {"b.mp4", "dir"}, {"b.mp4", "b.mp4"}, {"dir", "x"}} {
		if err := f.Move(tc[0], tc[1]); !errors.Is(err, ErrExists) {
			t.Errorf("Move(%q,%q) err=%v", tc[0], tc[1], err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, "b.mp4")); string(b) != "B" {
		t.Fatal("source damaged")
	}
	// Directories move whole; moving into itself is refused.
	if err := f.Move("dir", "moved/dir2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("moved/dir2/c.mp4"); err != nil {
		t.Fatal(err)
	}
	if err := f.Move("moved", "moved/inside"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("into itself: %v", err)
	}
	// Missing source, root, work dirs.
	if err := f.Move("nope", "q"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := f.Move("", "q"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("root: %v", err)
	}
	if err := f.Move("b.mp4", ".hydra-w/b.mp4"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("into work dir: %v", err)
	}
	// A file blocking the parent path is an error, not a clobber.
	if err := f.Move("b.mp4", "x/y/z/a.mp4/inner.mp4"); err == nil {
		t.Fatal("moved beneath a regular file")
	}
}

func TestRemove(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(root, "d", "f.mp4"), "F")
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("root: %v", err)
	}
	if err := f.Remove("."); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("dot: %v", err)
	}
	if err := f.Remove("d"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("non-empty: %v", err)
	}
	if err := f.Remove("d/f.mp4"); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("d"); err != nil {
		t.Fatalf("now-empty dir: %v", err)
	}
	if err := f.Remove("empty"); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("empty"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("gone: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal("root vanished")
	}
}

func TestUsage(t *testing.T) {
	f, root := newLib(t)
	put(t, filepath.Join(root, "f"), "data")
	used, free, err := f.Usage()
	if err != nil || used < 0 || free < 0 {
		t.Fatalf("used=%d free=%d err=%v", used, free, err)
	}
	if runtime.GOOS != "windows" && free == 0 && used == 0 {
		t.Fatal("statfs returned nothing")
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(""); !errors.Is(err, core.ErrInvalid) {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "file")
	put(t, f, "x")
	if _, err := New(filepath.Join(f, "sub")); err == nil {
		t.Fatal("want error under a regular file")
	}
}

func TestRootIsSymlinkResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	base := t.TempDir()
	real := filepath.Join(base, "real")
	put(t, filepath.Join(real, "a.txt"), "a")
	symlinkOrSkip(t, real, filepath.Join(base, "link"))
	f, err := New(filepath.Join(base, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("a.txt"); err != nil {
		t.Fatalf("a symlinked root must still work: %v", err)
	}
}

func TestSentinelsWrapInvalid(t *testing.T) {
	if !errors.Is(ErrExists, core.ErrInvalid) || !errors.Is(ErrNotEmpty, core.ErrInvalid) {
		t.Fatal("sentinels must wrap core.ErrInvalid")
	}
}
