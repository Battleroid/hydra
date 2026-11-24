package media

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const maxComponentBytes = 180

// sanitizePathComponent cleans one path segment, returning "" if nothing
// usable survives. Callers that need a guaranteed name use sanitizeComponent.
func sanitizePathComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r == 127:
			// drop
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.Trim(out, ". ")
	if out == "" {
		return ""
	}
	if len(out) > maxComponentBytes {
		out = strings.TrimSpace(truncateUTF8(out, maxComponentBytes))
	}
	switch strings.ToLower(out) {
	case "con", "prn", "aux", "nul", "com1", "com2", "com3", "com4",
		"lpt1", "lpt2", "lpt3", "lpt4":
		out = "_" + out
	}
	return out
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 { // continuation byte
		n--
	}
	return s[:n]
}

// SanitizeName cleans one file or folder name (control characters and
// <>:"/|?* removed, length capped at 180 bytes, reserved names escaped),
// falling back to "video" when nothing usable survives.
func SanitizeName(s string) string {
	if out := sanitizePathComponent(s); out != "" {
		return out
	}
	return "video"
}

// SplitRelPath cleans a relative path into safe segments. Empty, "." and ".."
// segments are dropped, so it can never point outside its root.
func SplitRelPath(rel string) []string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	var out []string
	for _, part := range strings.Split(rel, "/") {
		part = strings.TrimSpace(part)
		if part == "" || part == "." || part == ".." {
			continue
		}
		if clean := sanitizePathComponent(part); clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

// fallbackExt is the output extension: Spec.Ext, else one that fits the kind.
func fallbackExt(spec Spec) string {
	if e := strings.TrimPrefix(strings.TrimSpace(spec.Ext), "."); e != "" {
		return strings.ToLower(e)
	}
	if spec.Kind == core.KindDirect {
		if e := extFromURL(spec.URL); e != "" && len(e) <= 5 {
			return e
		}
	}
	return "mp4"
}

// resolveOutputPath applies the output directory and overwrite policy, and
// reports whether it claimed the path (created a placeholder this job owns).
// With the skip policy and an existing file it returns that path and
// errSkipExisting.
func resolveOutputPath(spec Spec) (string, bool, error) {
	dir := strings.TrimSpace(spec.OutputDir)
	if dir == "" || !filepath.IsAbs(dir) {
		return "", false, fmt.Errorf("output directory %q is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	if strings.ContainsAny(spec.Filename, `/\`) {
		return "", false, errors.New("file name must not contain path separators")
	}
	// The stem is always given its extension: "Ep 1.5 Title" has a dot in it
	// but no extension.
	name := SanitizeName(spec.Filename) + "." + fallbackExt(spec)

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, fmt.Errorf("cannot create output folder %q: %w", dir, err)
	}
	full := filepath.Join(dir, name)

	// The name is chosen when a job starts but the file is only written when it
	// finishes, so merely checking "does it exist?" lets two concurrent jobs
	// both pick the same free name and the second silently overwrites the
	// first. Instead each candidate is claimed by creating an empty placeholder
	// with O_EXCL, which the filesystem guarantees only one caller can win.
	// ffmpeg / the final move later overwrite the placeholder.
	switch spec.Overwrite {
	case core.OverwriteReplace:
		return full, false, nil // deliberately replaces; nothing is claimed
	case core.OverwriteSkip:
		ok, err := claimPath(full)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return full, false, errSkipExisting
		}
		return full, true, nil
	default: // rename
		if ok, err := claimPath(full); err != nil {
			return "", false, err
		} else if ok {
			return full, true, nil
		}
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		for i := 2; i < 1000; i++ {
			candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
			if ok, err := claimPath(candidate); err != nil {
				return "", false, err
			} else if ok {
				return candidate, true, nil
			}
		}
		return "", false, fmt.Errorf("could not find a free filename for %q", name)
	}
}

// claimPath atomically creates an empty file at p. It reports false (and no
// error) when something already exists there, and an error for anything else:
// a permissions problem must not be mistaken for "name taken".
func claimPath(p string) (bool, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("cannot create %q: %w", p, err)
	}
	return true, f.Close()
}

// audioOnlyExt reports whether an output extension holds sound only.
func audioOnlyExt(ext string) bool {
	switch strings.ToLower(ext) {
	case "m4a", "mka", "mp3", "aac", "opus", "ogg", "oga", "flac", "wav":
		return true
	}
	return false
}
