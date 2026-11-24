// Package library is the sandboxed view of the mounted download root: every
// path is relative and slash-separated, and nothing (dot-dot, absolute paths,
// symlinks pointing outside) can reach beyond the root.
package library

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// Errors. All wrap a core sentinel where one fits so the API can map them.
var (
	ErrExists   = fmt.Errorf("%w: destination exists", core.ErrInvalid)
	ErrNotEmpty = fmt.Errorf("%w: directory not empty", core.ErrInvalid)
)

// FS is a web.Library over a directory.
type FS struct {
	root string // absolute, symlinks resolved
}

var _ web.Library = (*FS)(nil)

// New opens (creating if needed) the library at root.
func New(root string) (*FS, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: empty library root", core.ErrInvalid)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	return &FS{root: real}, nil
}

// Root is the resolved absolute root directory.
func (f *FS) Root() string { return f.root }

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", core.ErrInvalid, fmt.Sprintf(format, a...))
}

func hiddenWork(name string) bool { return strings.HasPrefix(name, ".hydra-") }

// clean validates rel and returns its slash-separated canonical form ("" is
// the root). It rejects absolute paths, "..", backslashes, NULs and the
// internal .hydra-* work directories.
func clean(rel string) (string, error) {
	if strings.ContainsAny(rel, "\x00\\") {
		return "", invalid("bad character in path %q", rel)
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", invalid("path %q must be relative", rel)
	}
	var out []string
	for _, seg := range strings.Split(rel, "/") {
		switch {
		case seg == "" || seg == ".":
		case seg == "..":
			return "", invalid("path %q contains '..'", rel)
		case hiddenWork(seg):
			return "", fmt.Errorf("%w: %s", core.ErrNotFound, rel)
		default:
			out = append(out, seg)
		}
	}
	return strings.Join(out, "/"), nil
}

func (f *FS) inRoot(abs string) bool {
	r, err := filepath.Rel(f.root, abs)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

// resolve returns the absolute path for rel with the sandbox enforced: the
// deepest existing ancestor of the parent is symlink-resolved and must be
// inside the root. When followLeaf is set the leaf itself is also resolved
// (so a symlink pointing outside is refused); otherwise the link itself is
// the operand (Remove/Move act on links, not their targets).
func (f *FS) resolve(rel string, followLeaf bool) (abs, canon string, err error) {
	canon, err = clean(rel)
	if err != nil {
		return "", "", err
	}
	if canon == "" {
		return f.root, "", nil
	}
	abs = filepath.Join(f.root, filepath.FromSlash(canon))
	// Resolve the deepest existing ancestor of the parent directory.
	anc := filepath.Dir(abs)
	for {
		real, rerr := filepath.EvalSymlinks(anc)
		if rerr == nil {
			if !f.inRoot(real) {
				return "", "", invalid("path %q escapes the library", rel)
			}
			break
		}
		if !errors.Is(rerr, fs.ErrNotExist) || anc == f.root {
			return "", "", mapErr(rerr, rel)
		}
		anc = filepath.Dir(anc)
	}
	if followLeaf {
		if real, rerr := filepath.EvalSymlinks(abs); rerr == nil {
			if !f.inRoot(real) {
				return "", "", invalid("path %q escapes the library", rel)
			}
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return "", "", mapErr(rerr, rel)
		}
	}
	return abs, canon, nil
}

func mapErr(err error, rel string) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", core.ErrNotFound, rel)
	}
	return err
}

func entry(canon string, fi fs.FileInfo) web.Entry {
	name := canon
	if i := strings.LastIndexByte(canon, '/'); i >= 0 {
		name = canon[i+1:]
	}
	return web.Entry{Name: name, Path: canon, Dir: fi.IsDir(), Size: fi.Size(), ModTime: fi.ModTime()}
}

// List returns the entries of directory rel, directories first then by name.
// Dotfiles, .hydra-* work directories and symlinks leading outside the root
// are hidden.
func (f *FS) List(rel string) ([]web.Entry, error) {
	abs, canon, err := f.resolve(rel, true)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, mapErr(err, rel)
	}
	out := make([]web.Entry, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(abs, name)
		fi, err := os.Lstat(full)
		if err != nil {
			continue
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(full)
			if err != nil || !f.inRoot(real) {
				continue
			}
			if fi, err = os.Stat(full); err != nil {
				continue
			}
		}
		p := name
		if canon != "" {
			p = canon + "/" + name
		}
		e := entry(p, fi)
		e.Name = name
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// Stat describes one file or directory (links are followed within the root).
func (f *FS) Stat(rel string) (web.Entry, error) {
	abs, canon, err := f.resolve(rel, true)
	if err != nil {
		return web.Entry{}, err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return web.Entry{}, mapErr(err, rel)
	}
	return entry(canon, fi), nil
}

// Open opens a regular file for reading.
func (f *FS) Open(rel string) (io.ReadSeekCloser, web.Entry, error) {
	abs, canon, err := f.resolve(rel, true)
	if err != nil {
		return nil, web.Entry{}, err
	}
	fh, err := os.Open(abs)
	if err != nil {
		return nil, web.Entry{}, mapErr(err, rel)
	}
	fi, err := fh.Stat()
	if err != nil {
		_ = fh.Close()
		return nil, web.Entry{}, err
	}
	if fi.IsDir() {
		_ = fh.Close()
		return nil, web.Entry{}, invalid("%q is a directory", rel)
	}
	return fh, entry(canon, fi), nil
}

// Move renames from to to inside the root, creating parent directories. It
// refuses to overwrite anything.
func (f *FS) Move(from, to string) error {
	src, cf, err := f.resolve(from, false)
	if err != nil {
		return err
	}
	dst, ct, err := f.resolve(to, false)
	if err != nil {
		return err
	}
	if cf == "" || ct == "" {
		return invalid("cannot move the library root")
	}
	if _, err := os.Lstat(src); err != nil {
		return mapErr(err, from)
	}
	if cf == ct {
		return fmt.Errorf("%w: %s", ErrExists, to)
	}
	if strings.HasPrefix(ct, cf+"/") {
		return invalid("cannot move %q into itself", from)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, to)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// Re-check after creating directories: a symlinked parent that appeared
	// in between must not redirect the write.
	if _, _, err := f.resolve(to, false); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

// Remove deletes a file or an empty directory. The root and non-empty
// directories are refused.
func (f *FS) Remove(rel string) error {
	abs, canon, err := f.resolve(rel, false)
	if err != nil {
		return err
	}
	if canon == "" {
		return invalid("cannot remove the library root")
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return mapErr(err, rel)
	}
	if fi.IsDir() {
		des, err := os.ReadDir(abs)
		if err != nil {
			return err
		}
		if len(des) > 0 {
			return fmt.Errorf("%w: %s", ErrNotEmpty, rel)
		}
	}
	return os.Remove(abs)
}

// ErrBusy is a folder that holds a download in progress.
var ErrBusy = fmt.Errorf("%w: a download is still writing in that folder; cancel it or wait for it to finish", core.ErrInvalid)

// workStaleAfter is when a .hydra-* work folder with nothing written to it is
// taken as abandoned by a killed job, not as a download in progress: the same
// day media/workdir.go waits before it sweeps one.
const workStaleAfter = 24 * time.Hour

// newestWrite is the latest modification time under dir.
func newestWrite(dir string) time.Time {
	var newest time.Time
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	return newest
}

// Tally counts the files, folders and bytes under rel (a file counts as one
// file). Symlinks are counted as themselves and never followed, the way
// RemoveAll treats them. Busy reports a .hydra-* work folder written to within
// the last day: a download in progress.
func (f *FS) Tally(rel string) (web.Tally, error) {
	abs, canon, err := f.resolve(rel, false)
	if err != nil {
		return web.Tally{}, err
	}
	if canon == "" {
		return web.Tally{}, invalid("cannot remove the library root")
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return web.Tally{}, mapErr(err, rel)
	}
	var t web.Tally
	if !fi.IsDir() {
		t.Files, t.Bytes = 1, fi.Size()
		return t, nil
	}
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == abs {
			return nil
		}
		if d.IsDir() {
			if hiddenWork(d.Name()) && time.Since(newestWrite(p)) < workStaleAfter {
				t.Busy = true
			}
			t.Dirs++
			return nil
		}
		t.Files++
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			t.Bytes += fi.Size()
		}
		return nil
	})
	return t, err
}

// RemoveAll deletes rel and everything under it. The root is refused, a
// symlink (to a file or a folder) is removed as a link and its target is left
// alone, and so is a folder holding a recent .hydra-* work folder, because a
// download is writing there. An abandoned one (untouched for a day) goes with
// the rest.
func (f *FS) RemoveAll(rel string) error {
	abs, canon, err := f.resolve(rel, false)
	if err != nil {
		return err
	}
	if canon == "" {
		return invalid("cannot remove the library root")
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return mapErr(err, rel)
	}
	if !fi.IsDir() { // a file, or a symlink: only the entry goes
		return os.Remove(abs)
	}
	t, err := f.Tally(canon)
	if err != nil {
		return err
	}
	if t.Busy {
		return fmt.Errorf("%w (%s)", ErrBusy, canon)
	}
	// os.RemoveAll unlinks symlinks it meets instead of descending into them.
	return os.RemoveAll(abs)
}
