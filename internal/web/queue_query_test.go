package web

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/store"
)

// The parser tests read the clock as Tuesday 24 Nov 2026, 15:30 UTC.
var qNow = time.Date(2026, 11, 24, 15, 30, 0, 0, time.UTC)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestParseQueryKeys(t *testing.T) {
	type win = [2]time.Time
	for _, c := range []struct {
		name, q string
		check   func(f JobFilter) bool
		notes   []string // substrings, one per note
	}{
		{"status", "status:failed", func(f JobFilter) bool { return reflect.DeepEqual(f.Status, []core.Status{core.StatusFailed}) }, nil},
		{"status list", "status:failed,paused", func(f JobFilter) bool {
			return reflect.DeepEqual(f.Status, []core.Status{core.StatusPaused, core.StatusFailed})
		}, nil},
		{"status active", "status:active", func(f JobFilter) bool { return len(f.Status) == 3 }, nil},
		{"status negated", "-status:done,failed", func(f JobFilter) bool { return len(f.Status) == 7 && !hasStatus(f, core.StatusDone, core.StatusFailed) }, nil},
		{"status contradiction", "status:done -status:done", func(f JobFilter) bool { return reflect.DeepEqual(f.Status, []core.Status{noStatus}) }, nil},
		{"status bad", "status:bogus", func(f JobFilter) bool { return len(f.Status) == 0 }, []string{`"bogus" is not a status`}},
		{"status one bad one good", "status:bogus,done", func(f JobFilter) bool { return reflect.DeepEqual(f.Status, []core.Status{core.StatusDone}) }, []string{"not a status"}},
		{"key case", "STATUS:Done", func(f JobFilter) bool { return reflect.DeepEqual(f.Status, []core.Status{core.StatusDone}) }, nil},

		{"host", "host:Example.com", func(f JobFilter) bool { return reflect.DeepEqual(f.Hosts, []string{"example.com"}) }, nil},
		{"host list", "host:a.com,b.com", func(f JobFilter) bool { return reflect.DeepEqual(f.Hosts, []string{"a.com", "b.com"}) }, nil},
		{"host negated", "-host:x.com", func(f JobFilter) bool { return reflect.DeepEqual(f.NotHosts, []string{"x.com"}) && len(f.Hosts) == 0 }, nil},
		{"host wildcard", "host:*.x.com", func(f JobFilter) bool { return len(f.Hosts) == 0 }, []string{"wildcards"}},
		{"host negated wildcard", "-host:*.x.com", func(f JobFilter) bool { return len(f.NotHosts) == 0 }, []string{"wildcards"}},

		{"rule", "rule:default", func(f JobFilter) bool { return reflect.DeepEqual(f.Rules, []string{"default"}) }, nil},
		{"rule negated list", "-rule:a,b", func(f JobFilter) bool { return reflect.DeepEqual(f.NotRules, []string{"a", "b"}) }, nil},

		{"kind", "kind:HLS", func(f JobFilter) bool { return reflect.DeepEqual(f.Kinds, []string{"hls"}) }, nil},
		{"kind list", "kind:hls,dash", func(f JobFilter) bool { return reflect.DeepEqual(f.Kinds, []string{"hls", "dash"}) }, nil},
		{"kind negated", "-kind:direct", func(f JobFilter) bool { return reflect.DeepEqual(f.NotKinds, []string{"direct"}) }, nil},
		{"kind bad", "kind:mp4", func(f JobFilter) bool { return len(f.Kinds) == 0 }, []string{`"mp4" is not a kind`}},

		{"added today", "added:today", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 24), day(2026, 11, 25)}})
		}, nil},
		{"added yesterday", "added:yesterday", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 23), day(2026, 11, 24)}})
		}, nil},
		{"added 7d", "added:7d", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{qNow.Add(-7 * 24 * time.Hour), {}}})
		}, nil},
		{"added 12h", "added:12h", func(f JobFilter) bool { return f.AddedIn[0][0].Equal(qNow.Add(-12 * time.Hour)) }, nil},
		{"added 2w", "added:2w", func(f JobFilter) bool { return f.AddedIn[0][0].Equal(qNow.Add(-14 * 24 * time.Hour)) }, nil},
		{"added after", "added:>2026-11-20", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 21), {}}})
		}, nil},
		{"added before", "added:<2026-11-20", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{{}, day(2026, 11, 20)}})
		}, nil},
		{"added day", "added:2026-11-20", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 20), day(2026, 11, 21)}})
		}, nil},
		{"added range", "added:2026-11-20..2026-11-23", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 20), day(2026, 11, 24)}})
		}, nil},
		{"added bare operator", "added>2026-11-20", func(f JobFilter) bool {
			return reflect.DeepEqual(f.AddedIn, []win{{day(2026, 11, 21), {}}})
		}, nil},
		{"added negated", "-added:today", func(f JobFilter) bool { return len(f.AddedNot) == 1 && len(f.AddedIn) == 0 }, nil},
		{"added backwards", "added:2026-11-23..2026-11-20", func(f JobFilter) bool { return len(f.AddedIn) == 0 }, []string{"not a date filter"}},
		{"added bad date", "added:2026-13-45", func(f JobFilter) bool { return len(f.AddedIn) == 0 }, []string{"not a date filter"}},
		{"added zero days", "added:0d", func(f JobFilter) bool { return len(f.AddedIn) == 0 }, []string{"not a date filter"}},
		{"added words", "added:lately", func(f JobFilter) bool { return len(f.AddedIn) == 0 }, []string{`"lately" is not a date filter`}},

		{"size greater", "size:>1g", func(f JobFilter) bool { return reflect.DeepEqual(f.SizeIn, [][2]int64{{1_000_000_001, -1}}) }, nil},
		{"size less", "size:<500m", func(f JobFilter) bool { return reflect.DeepEqual(f.SizeIn, [][2]int64{{1, 499_999_999}}) }, nil},
		{"size bare operator", "size>1.5g", func(f JobFilter) bool { return reflect.DeepEqual(f.SizeIn, [][2]int64{{1_500_000_001, -1}}) }, nil},
		{"size range", "size:1g..2g", func(f JobFilter) bool { return reflect.DeepEqual(f.SizeIn, [][2]int64{{1_000_000_000, 2_000_000_000}}) }, nil},
		{"size units", "size:>10kb size:>2T size:>7", func(f JobFilter) bool {
			return reflect.DeepEqual(f.SizeIn, [][2]int64{{10_001, -1}, {2_000_000_000_001, -1}, {8, -1}})
		}, nil},
		{"size both bounds", "size:>1g size:<5g", func(f JobFilter) bool { return len(f.SizeIn) == 2 }, nil},
		{"size negated", "-size:>1g", func(f JobFilter) bool { return len(f.SizeNot) == 1 && len(f.SizeIn) == 0 }, nil},
		{"size plain number", "size:500m", func(f JobFilter) bool { return len(f.SizeIn) == 0 }, []string{"not a size filter"}},
		{"size bad unit", "size:>5x", func(f JobFilter) bool { return len(f.SizeIn) == 0 }, []string{"not a size filter"}},
		{"size backwards", "size:2g..1g", func(f JobFilter) bool { return len(f.SizeIn) == 0 }, []string{"not a size filter"}},
		{"size less than zero", "size:<0", func(f JobFilter) bool { return reflect.DeepEqual(f.SizeIn, [][2]int64{{1, 0}}) }, nil},

		{"words", "plain words", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"plain", "words"}) }, nil},
		{"phrase", `"two words" plain`, func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"two words", "plain"}) }, nil},
		{"phrase with a colon", `"re:zero"`, func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"re:zero"}) }, nil},
		{"negated word", "-draft", func(f JobFilter) bool { return reflect.DeepEqual(f.NotTerms, []string{"draft"}) && len(f.Terms) == 0 }, nil},
		{"negated phrase", `-"not this"`, func(f JobFilter) bool { return reflect.DeepEqual(f.NotTerms, []string{"not this"}) }, nil},
		{"lone dash", "-", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"-"}) }, nil},
		{"url is text", "https://example.com/x", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"https://example.com/x"}) }, nil},
		{"a>b is text", "a>b", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"a>b"}) }, nil},
		{"quoted value", `host:"example.com"`, func(f JobFilter) bool { return reflect.DeepEqual(f.Hosts, []string{"example.com"}) }, nil},
		{"unterminated quote", `"two words`, func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"two words"}) }, nil},

		{"unknown key", "colour:red words", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"words"}) }, []string{`Unknown filter "colour:"`}},
		{"unknown key, rest applies", "nope:x status:done -host:a.com", func(f JobFilter) bool {
			return len(f.Status) == 1 && reflect.DeepEqual(f.NotHosts, []string{"a.com"})
		}, []string{"Unknown filter"}},
		{"empty value", "status: words", func(f JobFilter) bool { return reflect.DeepEqual(f.Terms, []string{"words"}) && len(f.Status) == 0 }, []string{"status: needs a value"}},
		{"several bad", "status:x kind:y size:z", func(f JobFilter) bool { return true }, []string{"not a status", "not a kind", "not a size"}},

		{"everything", `status:failed -host:x.com rule:default kind:hls added:7d size:>1g "a b" -c`, func(f JobFilter) bool {
			return len(f.Status) == 1 && len(f.NotHosts) == 1 && len(f.Rules) == 1 && len(f.Kinds) == 1 && len(f.AddedIn) == 1 &&
				len(f.SizeIn) == 1 && reflect.DeepEqual(f.Terms, []string{"a b"}) && reflect.DeepEqual(f.NotTerms, []string{"c"})
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, notes := parseQueryAt(c.q, qNow, false, 1)
			if !c.check(f) {
				t.Errorf("parseQuery(%q) = %+v", c.q, f)
			}
			if len(notes) != len(c.notes) {
				t.Fatalf("parseQuery(%q) notes = %q, want %d", c.q, notes, len(c.notes))
			}
			for i, want := range c.notes {
				if !strings.Contains(notes[i], want) {
					t.Errorf("note %d = %q, want it to mention %q", i, notes[i], want)
				}
			}
		})
	}
}

func hasStatus(f JobFilter, sts ...core.Status) bool {
	for _, s := range f.Status {
		for _, w := range sts {
			if s == w {
				return true
			}
		}
	}
	return false
}

func TestParseQueryPagingAndHidden(t *testing.T) {
	f, _ := parseQuery("status:active", true, 3)
	if len(f.Status) != 3 || !f.ShowHidden || f.Offset != 2*pageSize || f.Limit != pageSize {
		t.Fatalf("active/hidden/page: %+v", f)
	}
	if f, _ := parseQuery("", false, 0); f.Offset != 0 {
		t.Fatalf("page 0: %+v", f)
	}
}

func TestParseAddedUsesTheClockZone(t *testing.T) {
	loc := time.FixedZone("x", -8*3600)
	now := time.Date(2026, 11, 24, 23, 0, 0, 0, loc)
	w, ok := parseAdded("today", now)
	if !ok || !w[0].Equal(time.Date(2026, 11, 24, 0, 0, 0, 0, loc)) || !w[1].Equal(time.Date(2026, 11, 25, 0, 0, 0, 0, loc)) {
		t.Fatalf("today in the clock's zone: %v", w)
	}
}

func TestParseSort(t *testing.T) {
	for _, c := range []struct {
		sort, dir string
		key       string
		desc      bool
	}{
		{"", "", "added", true},
		{"added", "asc", "added", false},
		{"added", "desc", "added", true},
		{"title", "", "title", false},
		{"title", "desc", "title", true},
		{"size", "", "size", true},
		{"size", "asc", "size", false},
		{"status", "", "status", false},
		{"updated", "", "updated", true},
		{"dest", "asc", "dest", false},
		{"host", "sideways", "host", false},
		{"progress", "asc", "added", false}, // not sortable: default key, the direction stays
		{"Title", "", "added", true},        // keys are exact
		{"created_at; DROP TABLE jobs", "", "added", true},
		{"title DESC, (SELECT 1)", "desc", "added", true},
		{"id", "asc", "added", false},
	} {
		key, desc := parseSort(c.sort, c.dir)
		if key != c.key || desc != c.desc {
			t.Errorf("parseSort(%q, %q) = %s, %v; want %s, %v", c.sort, c.dir, key, desc, c.key, c.desc)
		}
	}
	for _, k := range sortKeys {
		if sortLabels[k] == "" {
			t.Errorf("sort key %q has no label", k)
		}
	}
}

func TestQueueHrefDropsTheDefaults(t *testing.T) {
	for _, c := range []struct {
		q      string
		hidden bool
		key    string
		desc   bool
		want   string
	}{
		{"", false, "added", true, "/"},
		{"", false, "added", false, "/?dir=asc&sort=added"},
		{"status:failed", false, "added", true, "/?q=status%3Afailed"},
		{"a b", true, "size", true, "/?dir=desc&hidden=1&q=a+b&sort=size"},
		{"", false, "title", false, "/?dir=asc&sort=title"},
	} {
		if got := queueHref(c.q, c.hidden, c.key, c.desc); got != c.want {
			t.Errorf("queueHref(%q, %v, %s, %v) = %q, want %q", c.q, c.hidden, c.key, c.desc, got, c.want)
		}
	}
}

// The web layer and the store each keep the sort keys (the store as SQL); they must agree.
func TestSortKeysMatchTheStore(t *testing.T) {
	if !reflect.DeepEqual(sortKeys, store.SortKeys) {
		t.Fatalf("web sort keys %v, store sort keys %v", sortKeys, store.SortKeys)
	}
}

// JobFilter and store.Filter are converted field for field by queue.Manager.List.
func TestJobFilterConvertsToStoreFilter(t *testing.T) {
	_ = store.Filter(JobFilter{})
}
