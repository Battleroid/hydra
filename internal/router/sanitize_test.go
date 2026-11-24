package router

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeSegment(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain", "plain"},
		{"Café Ünï 日本語 🎬", "Café Ünï 日本語 🎬"},
		{`a<b>c:d"e|f?g*h\i`, "abcdefghi"},
		{"tab\there\x00nul\x1b[0m", "tabherenul[0m"},
		{"zero\u200bwidth\u202Ertl", "zerowidthrtl"},
		{"trailing dots...", "trailing dots"},
		{"  spaced  ", "spaced"},
		{".hidden", "hidden"},
		{".hydra-work", "hydra-work"},
		{"...", ""},
		{".", ""},
		{"", ""},
		{"CON", "_CON"},
		{"con", "_con"},
		{"nul.txt", "_nul.txt"},
		{"COM1", "_COM1"},
		{"LPT9.mp4", "_LPT9.mp4"},
		{"CON .txt", "_CON .txt"},
		{"CONSOLE", "CONSOLE"},
		{"COM10", "COM10"},
		{"a.CON", "a.CON"},
		{"bad\xffutf8", "badutf8"},
	}
	for _, tc := range tests {
		if got := SanitizeSegment(tc.in); got != tc.want {
			t.Errorf("SanitizeSegment(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeLengthCap(t *testing.T) {
	for _, tc := range []struct{ in, suffix string }{
		{strings.Repeat("a", 500), ""},
		{strings.Repeat("日", 200), ""}, // 600 bytes, 3-byte runes
		{strings.Repeat("🎬", 100), ""}, // 400 bytes, 4-byte runes
		{strings.Repeat("é", 150) + ".mp4", ".mp4"},
		{strings.Repeat("x", 300) + ".tar.gz", ".gz"},
	} {
		got := SanitizeSegment(tc.in)
		if len(got) > MaxSegmentBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, tc.suffix) {
			t.Errorf("%.20q...: len=%d valid=%v", tc.in, len(got), utf8.ValidString(got))
		}
		if len(got) < MaxSegmentBytes-4 {
			t.Errorf("%.20q...: over-truncated to %d", tc.in, len(got))
		}
	}
	// Exactly at the limit is untouched.
	s := strings.Repeat("b", MaxSegmentBytes)
	if SanitizeSegment(s) != s {
		t.Error("segment at the cap was changed")
	}
}

func TestSafeRel(t *testing.T) {
	tests := []struct {
		in, want string
		err      bool
	}{
		{"a/b/c", "a/b/c", false},
		{"/etc/passwd", "etc/passwd", false},
		{"a//b/./c/", "a/b/c", false},
		{`a\b`, "a/b", false},
		{"", "", false},
		{"../x", "", true},
		{"a/../b", "", true},
		{"a/ .. /b", "", true},
		{`..\x`, "", true},
		{"a/CON/b", "a/_CON/b", false},
		{"C:/Windows", "C/Windows", false},
	}
	for _, tc := range tests {
		got, err := SafeRel(tc.in)
		if tc.err {
			if !errors.Is(err, ErrUnsafePath) {
				t.Errorf("SafeRel(%q): err=%v", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("SafeRel(%q)=%q,%v want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestCheckUnder(t *testing.T) {
	for _, bad := range []string{"", "/abs", "../x", "a/../../x", ".."} {
		if err := checkUnder("/lib", bad); err == nil {
			t.Errorf("checkUnder(%q) = nil", bad)
		}
	}
	for _, ok := range []string{"a", "a/b.mp4", "..a/b"} {
		if err := checkUnder("/lib", ok); err != nil {
			t.Errorf("checkUnder(%q) = %v", ok, err)
		}
	}
}
