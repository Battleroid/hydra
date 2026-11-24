package web

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// The queue's query box: "status:failed -host:x.com added:7d size:>1g some words".
//
//	status:a,b   queued resolving downloading muxing paused done failed canceled skipped, or "active"
//	host:h       exact host; a comma list means any of them
//	rule:r       the routing rule that took the job
//	kind:k       hls, dash or direct
//	added:when   today, yesterday, 7d (also 12h, 2w), >2026-11-20, <2026-11-20, 2026-11-20, 2026-11-20..2026-11-23
//	size:s       >1g, <500m, 1g..2g (k, m, g, t are powers of 1000)
//	-key:value   anything but; also -word and -"a phrase"
//	"a phrase"   free text, matched in the title, page URL and destination
//
// Keys are not case sensitive and are ANDed; the values of a comma list are ORed.

var qfToken = regexp.MustCompile(`^(-?)([A-Za-z][\w.-]*)(:|>|<)(.*)$`)

// splitTerms splits a filter string on whitespace, keeping "quoted phrases".
func splitTerms(s string) []string {
	var out []string
	var cur strings.Builder
	inQ, has := false, false
	for _, r := range s {
		switch {
		case r == '"':
			inQ = !inQ
			has = true
			cur.WriteRune(r)
		case (r == ' ' || r == '\t' || r == '\n') && !inQ:
			if has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			has = true
			cur.WriteRune(r)
		}
	}
	if has {
		out = append(out, cur.String())
	}
	return out
}

func unquote(s string) string { return strings.Trim(s, `"`) }

// noStatus matches no job: the filter excluded everything it included.
const noStatus core.Status = "none"

// queueKinds are the values of kind:.
var queueKinds = []string{core.KindHLS, core.KindDASH, core.KindDirect}

// filterKeys are the keys the box understands, for the hint on unknown ones.
const filterKeys = "status, host, rule, kind, added, size"

// parseQuery turns the box's text into a JobFilter for page `page`. Notes say
// what could not be honoured; the rest of the query still applies.
func parseQuery(q string, showHidden bool, page int) (JobFilter, []string) {
	return parseQueryAt(q, time.Now(), showHidden, page)
}

// parseQueryAt is parseQuery with the clock given: "today" and "7d" are
// relative to now, and dates are read in now's time zone.
func parseQueryAt(q string, now time.Time, showHidden bool, page int) (JobFilter, []string) {
	f := JobFilter{ShowHidden: showHidden, Limit: pageSize, Offset: (max(page, 1) - 1) * pageSize}
	var notes []string
	include := map[core.Status]bool{}
	exclude := map[core.Status]bool{}
	note := func(format string, a ...any) { notes = append(notes, fmt.Sprintf(format, a...)) }
	for _, term := range splitTerms(q) {
		m := qfToken.FindStringSubmatch(term)
		if m == nil {
			// Free text, or -free text to leave out.
			if rest, ok := strings.CutPrefix(term, "-"); ok && unquote(rest) != "" {
				f.NotTerms = append(f.NotTerms, unquote(rest))
			} else if t := unquote(term); t != "" {
				f.Terms = append(f.Terms, t)
			}
			continue
		}
		neg, key, op, val := m[1] == "-", strings.ToLower(m[2]), m[3], unquote(m[4])
		if op != ":" {
			if key != "size" && key != "added" {
				f.Terms = append(f.Terms, unquote(term)) // "a>b" is text
				continue
			}
			val = op + val // size>1g reads as size:>1g
		}
		switch key {
		case "status", "host", "rule", "kind", "size", "added":
			if strings.TrimSpace(val) == "" {
				note("%s: needs a value", key)
				continue
			}
		default:
			if strings.HasPrefix(val, "//") { // https://...
				f.Terms = append(f.Terms, unquote(term))
				continue
			}
			note("Unknown filter %q. The keys are %s. Put quotes around text that has a colon in it.", key+":", filterKeys)
			continue
		}
		switch key {
		case "status":
			for _, w := range strings.Split(val, ",") {
				ss, ok := expandStatus(strings.TrimSpace(w))
				if !ok {
					note("%q is not a status", w)
					continue
				}
				for _, st := range ss {
					if neg {
						exclude[st] = true
					} else {
						include[st] = true
					}
				}
			}
		case "host":
			var hosts []string
			for _, h := range strings.Split(val, ",") {
				h = strings.ToLower(strings.TrimSpace(h))
				switch {
				case h == "":
				case strings.Contains(h, "*"):
					note("Host wildcards are not supported; type the full host")
				default:
					hosts = append(hosts, h)
				}
			}
			if neg {
				f.NotHosts = append(f.NotHosts, hosts...)
			} else {
				f.Hosts = append(f.Hosts, hosts...)
			}
		case "rule":
			var rules []string
			for _, r := range strings.Split(val, ",") {
				if r = strings.TrimSpace(r); r != "" {
					rules = append(rules, r)
				}
			}
			if neg {
				f.NotRules = append(f.NotRules, rules...)
			} else {
				f.Rules = append(f.Rules, rules...)
			}
		case "kind":
			var kinds []string
			for _, k := range strings.Split(val, ",") {
				k = strings.ToLower(strings.TrimSpace(k))
				switch {
				case k == "":
				case !containsStr(queueKinds, k):
					note("%q is not a kind; use %s", k, strings.Join(queueKinds, ", "))
				default:
					kinds = append(kinds, k)
				}
			}
			if neg {
				f.NotKinds = append(f.NotKinds, kinds...)
			} else {
				f.Kinds = append(f.Kinds, kinds...)
			}
		case "added":
			w, ok := parseAdded(val, now)
			switch {
			case !ok:
				note("%q is not a date filter. Try today, 7d, >2026-11-20, <2026-11-20 or 2026-11-20..2026-11-23", val)
			case neg:
				f.AddedNot = append(f.AddedNot, w)
			default:
				f.AddedIn = append(f.AddedIn, w)
			}
		case "size":
			r, ok := parseSize(val)
			switch {
			case !ok:
				note("%q is not a size filter. Try >1g, <500m or 1g..2g", val)
			case neg:
				f.SizeNot = append(f.SizeNot, r)
			default:
				f.SizeIn = append(f.SizeIn, r)
			}
		}
	}
	if len(include) > 0 || len(exclude) > 0 {
		for _, st := range allStatuses {
			if (len(include) == 0 || include[st]) && !exclude[st] {
				f.Status = append(f.Status, st)
			}
		}
		if len(f.Status) == 0 {
			f.Status = []core.Status{noStatus}
		}
	}
	return f, notes
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

const dateLayout = "2006-01-02"

var relAge = regexp.MustCompile(`^(\d{1,4})([hdw])$`)

// parseAdded reads the value of added: as a window [from, to) on the creation
// time; a zero end is open. A day runs from midnight to midnight.
//
//	today, yesterday         those days
//	7d, 12h, 2w              that long ago until now
//	2026-11-20               that day
//	>2026-11-20              after that day (from the next midnight)
//	<2026-11-20              before that day (until its midnight)
//	2026-11-20..2026-11-23   both days and the ones between
func parseAdded(v string, now time.Time) ([2]time.Time, bool) {
	var none [2]time.Time
	loc := now.Location()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	day := func(s string) (time.Time, bool) {
		t, err := time.ParseInLocation(dateLayout, s, loc)
		return t, err == nil
	}
	next := func(t time.Time) time.Time { return t.AddDate(0, 0, 1) }
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "today":
		return [2]time.Time{midnight, next(midnight)}, true
	case "yesterday":
		return [2]time.Time{midnight.AddDate(0, 0, -1), midnight}, true
	}
	if m := relAge.FindStringSubmatch(v); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n == 0 {
			return none, false
		}
		d := time.Duration(n) * time.Hour
		switch m[2] {
		case "d":
			d *= 24
		case "w":
			d *= 24 * 7
		}
		return [2]time.Time{now.Add(-d), {}}, true
	}
	if rest, ok := strings.CutPrefix(v, ">"); ok {
		t, ok := day(rest)
		return [2]time.Time{next(t), {}}, ok
	}
	if rest, ok := strings.CutPrefix(v, "<"); ok {
		t, ok := day(rest)
		return [2]time.Time{{}, t}, ok
	}
	if a, b, ok := strings.Cut(v, ".."); ok {
		from, ok1 := day(a)
		to, ok2 := day(b)
		if !ok1 || !ok2 || to.Before(from) {
			return none, false
		}
		return [2]time.Time{from, next(to)}, true
	}
	t, ok := day(v)
	return [2]time.Time{t, next(t)}, ok
}

var sizeNum = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([kmgt]?)b?$`)

// parseBytes reads "500m", "1.5g", "2048": powers of 1000, as the page shows.
func parseBytes(s string) (int64, bool) {
	m := sizeNum.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	switch m[2] {
	case "k":
		n *= 1e3
	case "m":
		n *= 1e6
	case "g":
		n *= 1e9
	case "t":
		n *= 1e12
	}
	if n > float64(math.MaxInt64/4) {
		return 0, false
	}
	return int64(math.Round(n)), true
}

// parseSize reads the value of size: as an inclusive byte range [min, max]; a
// negative max is open. Jobs with no size yet (0) never match ">" or "<": the
// range starts at 1 byte.
func parseSize(v string) ([2]int64, bool) {
	v = strings.TrimSpace(v)
	switch {
	case strings.HasPrefix(v, ">"):
		n, ok := parseBytes(v[1:])
		return [2]int64{n + 1, -1}, ok
	case strings.HasPrefix(v, "<"):
		n, ok := parseBytes(v[1:])
		return [2]int64{1, max(n-1, 0)}, ok
	}
	if a, b, ok := strings.Cut(v, ".."); ok {
		lo, ok1 := parseBytes(a)
		hi, ok2 := parseBytes(b)
		return [2]int64{lo, hi}, ok1 && ok2 && lo <= hi
	}
	return [2]int64{}, false
}

// ---- sorting ----

// sortKeys are the columns the queue sorts by, in the order the sort menu lists
// them. The store keeps its own whitelist of SQL; a test holds the two together.
var sortKeys = []string{"title", "host", "status", "size", "dest", "added", "updated"}

const (
	defaultSort = "added"
	sortAsc     = "asc"
	sortDesc    = "desc"
)

// sortLabels name the sort keys for the menu.
var sortLabels = map[string]string{
	"title": "Title", "host": "Host", "status": "Status", "size": "Size", "dest": "Destination", "added": "Added", "updated": "Last change",
}

// defaultDir is the way a column runs when first picked: sizes and times
// biggest or newest first, text A to Z, status running first.
func defaultDir(key string) string {
	switch key {
	case "size", "added", "updated":
		return sortDesc
	}
	return sortAsc
}

// parseSort reads ?sort= and ?dir=. Anything it does not know falls back to the
// default (added, newest first), so the value never reaches SQL as given.
func parseSort(sort, dir string) (key string, desc bool) {
	key = defaultSort
	if containsStr(sortKeys, sort) {
		key = sort
	}
	switch dir {
	case sortAsc:
		return key, false
	case sortDesc:
		return key, true
	}
	return key, defaultDir(key) == sortDesc
}

// queueSchema is the QueryFilter's key list: only what the queue can filter by.
// size and added are "text" so the box keeps values like ">1g" and "7d" for the
// server to read (a number key would drop them).
func queueSchema() map[string]any {
	vals := []string{"active"}
	for _, st := range allStatuses {
		vals = append(vals, string(st))
	}
	return map[string]any{"keys": []map[string]any{
		{"key": "status", "desc": "queued, active, done, failed", "type": "enum", "values": vals},
		{"key": "host", "desc": "exact host, e.g. example.com", "type": "text"},
		{"key": "rule", "desc": "routing rule name", "type": "text"},
		{"key": "kind", "desc": "hls, dash or direct", "type": "enum", "values": queueKinds},
		{"key": "added", "desc": "today, 7d, >2026-11-20, 2026-11-20..2026-11-23", "type": "text"},
		{"key": "size", "desc": ">1g, <500m, 1g..2g", "type": "text"},
	}}
}
