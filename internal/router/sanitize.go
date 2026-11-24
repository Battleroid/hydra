package router

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// MaxSegmentBytes caps every path segment (most filesystems allow 255 bytes;
// the margin leaves room for the ".part"/rename suffixes the downloader adds).
const MaxSegmentBytes = 200

// ErrUnsafePath is returned when a rendered path cannot be made safe, for
// example because a segment is "..". It wraps core.ErrInvalid.
var ErrUnsafePath = fmt.Errorf("%w: unsafe path", core.ErrInvalid)

var reserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// SanitizeSegment makes one path segment safe on Linux, SMB and Windows
// filesystems: it drops control and format characters and <>:"|?*\ , trims
// leading and trailing dots/spaces (so no hidden files and no ".hydra-*"
// collisions), prefixes Windows reserved device names with "_", and caps the
// length at MaxSegmentBytes without splitting a UTF-8 sequence or losing a
// short extension. The result may be empty. Callers must reject ".." before
// calling (see splitPath), because sanitising would erase it.
func SanitizeSegment(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
		case strings.ContainsRune("<>:\"|?*\\/", r):
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimFunc(b.String(), func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	out = capSegment(out)
	if out == "" {
		return ""
	}
	base := out
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	if reserved[strings.ToUpper(strings.TrimRight(base, " "))] {
		out = "_" + out
	}
	return out
}

// capSegment truncates s to MaxSegmentBytes on a rune boundary, keeping a
// short trailing extension intact.
func capSegment(s string) string {
	if len(s) <= MaxSegmentBytes {
		return s
	}
	ext := ""
	if e := filepath.Ext(s); len(e) > 1 && len(e) <= 12 && !strings.Contains(e, " ") {
		ext = e
	}
	stem := cutBytes(strings.TrimSuffix(s, ext), MaxSegmentBytes-len(ext))
	stem = strings.TrimFunc(stem, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	return stem + ext
}

func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// splitPath splits a rendered path on "/" (and "\", which clients and
// Windows-minded templates use too), rejects ".." segments, drops "." and
// empty ones, and sanitises the rest. A leading "/" is simply dropped: the
// result is always relative.
func splitPath(p string) ([]string, error) {
	var out []string
	for _, raw := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if strings.TrimSpace(raw) == ".." {
			return nil, fmt.Errorf("%w: %q contains a '..' segment", ErrUnsafePath, p)
		}
		if seg := SanitizeSegment(raw); seg != "" {
			out = append(out, seg)
		}
	}
	return out, nil
}

// SafeRel sanitises a client- or template-supplied relative path and returns
// it slash-separated. It errors on "..", and on anything that would not stay
// under the library root. The empty path is returned as "".
func SafeRel(p string) (string, error) {
	segs, err := splitPath(p)
	if err != nil {
		return "", err
	}
	rel := strings.Join(segs, "/")
	if rel == "" {
		return "", nil
	}
	if err := checkUnder("", rel); err != nil {
		return "", err
	}
	return rel, nil
}

// checkUnder verifies, lexically, that rel joined onto root stays inside root.
// An empty root is checked against a synthetic one.
func checkUnder(root, rel string) error {
	if root == "" {
		root = string(filepath.Separator) + "root"
	}
	root = filepath.Clean(root)
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || filepath.VolumeName(rel) != "" {
		return fmt.Errorf("%w: %q is not a relative path", ErrUnsafePath, rel)
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	r, err := filepath.Rel(root, full)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q escapes the library root", ErrUnsafePath, rel)
	}
	return nil
}
