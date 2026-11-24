package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

var sortBase = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// seedSortable stores jobs that differ in every sortable column. Two of them
// (b1, b2) tie on everything but their id so the tiebreak shows.
//
//	id  title   host   status       size  dest   created  kind    rule
//	a   Alpha   z.com  done         300   c.mp4  +1h      hls     default
//	b1  bravo   m.com  failed       0     -      +2h      -       default
//	b2  Bravo   m.com  failed       0     -      +2h      -       slow
//	c   charlie a.com  downloading  50    B.mp4  +3h      dash    slow
//	d   delta   a.com  queued       0     a.mp4  +4h      -       default
//	e   echo    m.com  paused       1000  -      +5h      direct  default
//	f   foxtrot z.com  canceled     20    -      +6h      hls     default
func seedSortable(t *testing.T) *Store {
	t.Helper()
	s := openTest(t)
	ctx := context.Background()
	type row struct {
		id, title, host string
		st              core.Status
		size            int64
		dest, kind      string
		hours           int
		rule            string
	}
	for _, r := range []row{
		{"a", "Alpha", "z.com", core.StatusDone, 300, "c.mp4", core.KindHLS, 1, "default"},
		{"b1", "bravo", "m.com", core.StatusFailed, 0, "", "", 2, "default"},
		{"b2", "Bravo", "m.com", core.StatusFailed, 0, "", "", 2, "slow"},
		{"c", "charlie", "a.com", core.StatusDownloading, 50, "B.mp4", core.KindDASH, 3, "slow"},
		{"d", "delta", "a.com", core.StatusQueued, 0, "a.mp4", "", 4, "default"},
		{"e", "echo", "m.com", core.StatusPaused, 1000, "", core.KindDirect, 5, "default"},
		{"f", "foxtrot", "z.com", core.StatusCanceled, 20, "", core.KindHLS, 6, "default"},
	} {
		at := sortBase.Add(time.Duration(r.hours) * time.Hour)
		j := &core.Job{ID: r.id, Title: r.title, Host: r.host, Status: r.st, Size: r.size, DestPath: r.dest, Rule: r.rule,
			Request: core.Request{PageURL: "https://" + r.host + "/" + r.id}, CreatedAt: at, UpdatedAt: sortBase.Add(time.Duration(10-r.hours) * time.Hour)}
		if r.kind != "" {
			j.Resolved = &core.Resolved{Kind: r.kind, URL: "https://cdn/x"}
		}
		if err := s.PutJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func ids(t *testing.T, s *Store, f Filter) string {
	t.Helper()
	jobs, total, err := s.ListJobs(context.Background(), f)
	if err != nil {
		t.Fatalf("ListJobs(%+v): %v", f, err)
	}
	if f.Limit == 0 && total != len(jobs) {
		t.Fatalf("total %d but %d rows", total, len(jobs))
	}
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.ID
	}
	return strings.Join(out, " ")
}

func TestListJobsSortKeys(t *testing.T) {
	s := seedSortable(t)
	// Ties (b1/b2) always come newest first, then by id descending, whichever way the column runs.
	want := map[string][2]string{
		// title: Alpha, bravo/Bravo (tie, newest first = b2 b1 by id desc), charlie, delta, echo, foxtrot
		"title": {"a b2 b1 c d e f", "f e d c b2 b1 a"},
		// host: a.com (c +3h, d +4h: newest first d c), m.com (b2 b1 e: e +5h first, then b2 b1), z.com (f +6h, a +1h)
		"host": {"d c e b2 b1 f a", "f a e b2 b1 d c"},
		// status rank: downloading, queued, paused, failed(b2 b1), done, then canceled
		"status": {"c d e b2 b1 a f", "f a b2 b1 e d c"},
		// size: 0 (d, b2, b1 newest first), 20 f, 50 c, 300 a, 1000 e
		"size": {"d b2 b1 f c a e", "e a c f d b2 b1"},
		// dest, no case: "" (f, e, b2, b1 newest first), a.mp4 d, B.mp4 c, c.mp4 a
		"dest": {"f e b2 b1 d c a", "a c d f e b2 b1"},
		// added
		"added": {"a b1 b2 c d e f", "f e d c b2 b1 a"},
		// updated_at = base+(10-hours)h: f is oldest, a newest
		"updated": {"f e d c b2 b1 a", "a b2 b1 c d e f"},
	}
	for _, key := range SortKeys {
		w, ok := want[key]
		if !ok {
			t.Fatalf("no expectation for sort key %q", key)
		}
		if got := ids(t, s, Filter{Sort: key}); got != w[0] {
			t.Errorf("sort %s asc: %s, want %s", key, got, w[0])
		}
		if got := ids(t, s, Filter{Sort: key, Desc: true}); got != w[1] {
			t.Errorf("sort %s desc: %s, want %s", key, got, w[1])
		}
	}
}

func TestListJobsSortPagesAreStable(t *testing.T) {
	s := seedSortable(t)
	for _, key := range SortKeys {
		for _, desc := range []bool{false, true} {
			all := ids(t, s, Filter{Sort: key, Desc: desc})
			var paged []string
			for off := 0; off < 7; off += 2 {
				paged = append(paged, ids(t, s, Filter{Sort: key, Desc: desc, Limit: 2, Offset: off}))
			}
			if got := strings.Join(paged, " "); got != all {
				t.Errorf("%s desc=%v: pages %q differ from the whole %q", key, desc, got, all)
			}
		}
	}
}

func TestListJobsDefaultIsNewestFirst(t *testing.T) {
	s := seedSortable(t)
	const newest = "f e d c b2 b1 a"
	for _, f := range []Filter{{}, {Desc: false}, {Sort: ""}, {Sort: "bogus"}, {Sort: "bogus", Desc: true}} {
		if got := ids(t, s, f); got != newest {
			t.Errorf("%+v: %s, want %s", f, got, newest)
		}
	}
}

// A sort that looks like SQL is not a key: the default order applies and nothing runs.
func TestListJobsSortInjectionFallsBack(t *testing.T) {
	s := seedSortable(t)
	const newest = "f e d c b2 b1 a"
	for _, key := range []string{
		"created_at; DROP TABLE jobs", "title; DROP TABLE jobs--", "id", "size DESC, (SELECT 1)", "1", "title,size",
		"(SELECT CASE WHEN 1 THEN title END)", "TITLE", " title", "title ", "added\x00", "title' OR '1'='1", "",
	} {
		for _, desc := range []bool{false, true} {
			if got := ids(t, s, Filter{Sort: key, Desc: desc}); got != newest {
				t.Errorf("sort %q desc=%v: %s, want the default %s", key, desc, got, newest)
			}
		}
	}
	if got := ids(t, s, Filter{}); got != newest {
		t.Fatalf("table damaged: %s", got)
	}
}

func TestListJobsOrderByEndsInTheID(t *testing.T) {
	for _, key := range append([]string{"", "x"}, SortKeys...) {
		for _, desc := range []bool{false, true} {
			if got := orderBy(key, desc); !strings.HasSuffix(got, "id DESC") && !strings.HasSuffix(got, "id ASC") {
				t.Errorf("orderBy(%q, %v) = %s: no id tiebreak", key, desc, got)
			}
		}
	}
}

func TestListJobsFilters(t *testing.T) {
	s := seedSortable(t)
	h := func(n int) time.Time { return sortBase.Add(time.Duration(n) * time.Hour) }
	for _, c := range []struct {
		name string
		f    Filter
		want string
	}{
		{"hosts", Filter{Hosts: []string{"a.com", "z.com"}}, "f d c a"},
		{"not hosts", Filter{NotHosts: []string{"m.com"}}, "f d c a"},
		{"hosts and not hosts", Filter{Hosts: []string{"a.com", "m.com"}, NotHosts: []string{"m.com"}}, "d c"},
		{"rules", Filter{Rules: []string{"slow"}}, "c b2"},
		{"rules ignore case", Filter{Rules: []string{"SLOW"}}, "c b2"},
		{"not rules", Filter{NotRules: []string{"default"}}, "c b2"},
		{"kinds", Filter{Kinds: []string{"hls"}}, "f a"},
		{"kinds list", Filter{Kinds: []string{"hls", "dash"}}, "f c a"},
		{"not kind keeps jobs with no kind", Filter{NotKinds: []string{"hls"}}, "e d c b2 b1"},
		{"not several kinds", Filter{NotKinds: []string{"hls", "dash", "direct"}}, "d b2 b1"},
		{"added from", Filter{AddedIn: [][2]time.Time{{h(4), {}}}}, "f e d"},
		{"added until", Filter{AddedIn: [][2]time.Time{{{}, h(3)}}}, "b2 b1 a"},
		{"added window is half open", Filter{AddedIn: [][2]time.Time{{h(2), h(4)}}}, "c b2 b1"},
		{"added two windows both hold", Filter{AddedIn: [][2]time.Time{{h(2), {}}, {{}, h(4)}}}, "c b2 b1"},
		{"added not", Filter{AddedNot: [][2]time.Time{{h(2), h(5)}}}, "f e a"},
		{"size over", Filter{SizeIn: [][2]int64{{301, -1}}}, "e"},
		{"size under (unknown excluded)", Filter{SizeIn: [][2]int64{{1, 299}}}, "f c"},
		{"size range inclusive", Filter{SizeIn: [][2]int64{{50, 300}}}, "c a"},
		{"size not", Filter{SizeNot: [][2]int64{{301, -1}}}, "f d c b2 b1 a"},
		{"size not under keeps unknown", Filter{SizeNot: [][2]int64{{1, 299}}}, "e d b2 b1 a"},
		{"terms are each a substring", Filter{Terms: []string{"m.com", "bravo"}}, "b2 b1"},
		{"phrase is one substring", Filter{Terms: []string{"lpha"}}, "a"},
		{"term in dest", Filter{Terms: []string{"b.mp4"}}, "c"},
		{"not terms", Filter{Terms: []string{"m.com"}, NotTerms: []string{"echo"}}, "b2 b1"},
		{"like wildcards are literal", Filter{Terms: []string{"%"}}, ""},
		{"status and kind and size", Filter{Status: []core.Status{core.StatusDone, core.StatusCanceled}, Kinds: []string{"hls"}, SizeIn: [][2]int64{{100, -1}}}, "a"},
		{"hidden", Filter{Hosts: []string{"a.com"}, ShowHidden: false}, "d c"},
	} {
		if got := ids(t, s, c.f); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// Hidden jobs only with ShowHidden.
	j, _ := s.GetJob(context.Background(), "d")
	j.Hidden = true
	if err := s.PutJob(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, s, Filter{Hosts: []string{"a.com"}}); got != "c" {
		t.Errorf("hidden job listed: %q", got)
	}
	if got := ids(t, s, Filter{Hosts: []string{"a.com"}, ShowHidden: true}); got != "d c" {
		t.Errorf("show hidden: %q", got)
	}
}

// Counting and paging see the same filter and order.
func TestListJobsTotalWithFilterAndPage(t *testing.T) {
	s := seedSortable(t)
	jobs, total, err := s.ListJobs(context.Background(), Filter{NotKinds: []string{"hls"}, Sort: "size", Desc: true, Limit: 2, Offset: 1})
	if err != nil || total != 5 || len(jobs) != 2 || jobs[0].ID != "c" || jobs[1].ID != "d" {
		t.Fatalf("total=%d %v err=%v", total, jobs, err)
	}
}

// The migration makes the kind expression indexable: the filter's SQL uses it.
func TestKindFilterUsesTheIndex(t *testing.T) {
	s := seedSortable(t)
	var have int
	if err := s.r.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name IN ('jobs_kind','jobs_size','jobs_updated','jobs_rule','jobs_title','jobs_dest')`).Scan(&have); err != nil || have != 6 {
		t.Fatalf("indexes: %d %v", have, err)
	}
	rows, err := s.r.Query(`EXPLAIN QUERY PLAN SELECT id FROM jobs WHERE `+kindExpr+` IN (?)`, "hls")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, "|"), "jobs_kind") {
		t.Errorf("kind filter does not use jobs_kind: %v", plan)
	}
}

func TestSortKeysAreAllHandled(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range SortKeys {
		if orderBy(k, false) == orderBy("", false) {
			t.Errorf("sort key %q falls through to the default order", k)
		}
		if seen[k] {
			t.Errorf("duplicate sort key %q", k)
		}
		seen[k] = true
	}
}
