package web_test

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// seedSorted adds jobs that order differently by title, host, size and age.
//
//	id  title   host  status       size  added
//	s1  Tango   b.tv  done         500   -4h
//	s2  alpha   c.tv  failed       0     -3h
//	s3  Mike    a.tv  downloading  0     -2h
//	s4  Zulu    b.tv  done         9000  -1h
func seedSorted(e *env) {
	now := time.Now()
	for _, j := range []core.Job{
		{ID: "s1", Title: "Tango", Host: "b.tv", Status: core.StatusDone, Size: 500, CreatedAt: now.Add(-4 * time.Hour), Rule: "default", DestPath: "Inbox/Tango.mp4"},
		{ID: "s2", Title: "alpha", Host: "c.tv", Status: core.StatusFailed, CreatedAt: now.Add(-3 * time.Hour), Rule: "slow"},
		{ID: "s3", Title: "Mike", Host: "a.tv", Status: core.StatusDownloading, CreatedAt: now.Add(-2 * time.Hour), Rule: "default"},
		{ID: "s4", Title: "Zulu", Host: "b.tv", Status: core.StatusDone, Size: 9000, CreatedAt: now.Add(-time.Hour), Rule: "default", DestPath: "Inbox/Zulu.mp4",
			Resolved: &core.Resolved{Kind: core.KindDASH}},
	} {
		j.Request = core.Request{PageURL: "https://" + j.Host + "/" + j.ID}
		e.jobs.Add(j)
	}
}

// order is the titles of the rows in the page, top to bottom.
func order(t *testing.T, body string) string {
	t.Helper()
	var out []string
	for _, m := range regexp.MustCompile(`data-row data-id="(s\d)"`).FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return strings.Join(out, " ")
}

// ariaSort is the aria-sort of the header whose button sorts by key.
func ariaSort(t *testing.T, body, key string) string {
	t.Helper()
	m := regexp.MustCompile(`<th[^>]*aria-sort="(\w+)"><button[^>]*data-sort="` + key + `"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no sortable header for %q in:\n%s", key, clip(body))
	}
	return m[1]
}

// headHref is where the header button for key goes.
func headHref(t *testing.T, body, key string) string {
	t.Helper()
	m := regexp.MustCompile(`<button type="button" class="pb-th-sort" data-sort="` + key + `" hx-get="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no header button for %q", key)
	}
	return strings.ReplaceAll(m[1], "&amp;", "&")
}

func TestQueueSortHeaders(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()

	// The default is Added, newest first, and the page says so.
	_, body := e.get("/", nil)
	if got := order(t, body); got != "s4 s3 s2 s1" {
		t.Errorf("default order: %s", got)
	}
	for key, want := range map[string]string{"added": "descending", "title": "none", "host": "none", "status": "none", "size": "none", "dest": "none"} {
		if got := ariaSort(t, body, key); got != want {
			t.Errorf("default aria-sort %s = %s, want %s", key, got, want)
		}
	}
	mustContain(t, "default", body, `class="pb-th-sort"`)
	mustNotContain(t, "default carries no sort inputs", body, `name="sort"`, `name="dir"`)
	// Progress has no sort button, and clicking the current column flips it.
	mustNotContain(t, "progress", body, `data-sort="progress"`)
	if got := headHref(t, body, "added"); got != "/?dir=asc&sort=added" {
		t.Errorf("added href: %s", got)
	}
	// A column that is not current opens in its natural direction: text A to Z, size biggest first.
	for key, want := range map[string]string{"title": "/?dir=asc&sort=title", "size": "/?dir=desc&sort=size", "status": "/?dir=asc&sort=status", "host": "/?dir=asc&sort=host", "dest": "/?dir=asc&sort=dest"} {
		if got := headHref(t, body, key); got != want {
			t.Errorf("%s href: %s, want %s", key, got, want)
		}
	}
}

func TestQueueSortOrders(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	for _, c := range []struct{ q, order, key, aria string }{
		{"sort=title&dir=asc", "s2 s3 s1 s4", "title", "ascending"}, // case-insensitive
		{"sort=title&dir=desc", "s4 s1 s3 s2", "title", "descending"},
		{"sort=title", "s2 s3 s1 s4", "title", "ascending"},
		{"sort=host&dir=asc", "s3 s4 s1 s2", "host", "ascending"},     // a.tv, b.tv (s4 newer than s1), c.tv
		{"sort=status&dir=asc", "s3 s2 s4 s1", "status", "ascending"}, // downloading, failed, then done (s4 is newer than s1)
		{"sort=size", "s4 s1 s3 s2", "size", "descending"},
		{"sort=size&dir=asc", "s3 s2 s1 s4", "size", "ascending"},
		{"sort=added&dir=asc", "s1 s2 s3 s4", "added", "ascending"},
		{"sort=dest&dir=asc", "s3 s2 s1 s4", "dest", "ascending"},
	} {
		_, body := e.get("/?"+c.q, nil)
		if got := order(t, body); got != c.order {
			t.Errorf("?%s: order %s, want %s", c.q, got, c.order)
		}
		if got := ariaSort(t, body, c.key); got != c.aria {
			t.Errorf("?%s: aria-sort %s = %s, want %s", c.q, c.key, got, c.aria)
		}
		for _, other := range []string{"title", "host", "status", "size", "dest", "added"} {
			if other != c.key && ariaSort(t, body, other) != "none" {
				t.Errorf("?%s: %s should be unsorted", c.q, other)
			}
		}
	}
}

func TestQueueSortRoundTrip(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	// What a header click requests is what the next page asks to flip, and the filter and Hidden stay.
	_, body := e.get("/?"+url.Values{"q": {"status:done"}, "hidden": {"1"}, "sort": {"size"}, "dir": {"asc"}}.Encode(), nil)
	if got := order(t, body); got != "s1 s4" {
		t.Errorf("filtered and sorted: %s", got)
	}
	href := headHref(t, body, "size")
	u, err := url.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	v := u.Query()
	if v.Get("q") != "status:done" || v.Get("hidden") != "1" || v.Get("sort") != "size" || v.Get("dir") != "desc" || v.Get("page") != "" {
		t.Errorf("size href %s: the click should flip the direction and keep the rest", href)
	}
	// Another column keeps the filter too.
	v = mustParse(t, headHref(t, body, "title")).Query()
	if v.Get("q") != "status:done" || v.Get("sort") != "title" || v.Get("dir") != "asc" {
		t.Errorf("title href: %v", v)
	}
	// Following it: the new page agrees with the click.
	_, body = e.get(href, nil)
	if got := order(t, body); got != "s4 s1" {
		t.Errorf("after the click: %s", got)
	}
	if ariaSort(t, body, "size") != "descending" {
		t.Error("size should now be descending")
	}
	// The filter form submits the sort along with the query, from the results fragment.
	mustContain(t, "form inputs", body, `<input type="hidden" form="jobs-filter" name="sort" value="size">`, `<input type="hidden" form="jobs-filter" name="dir" value="desc">`)
	// Back to the default drops sort and dir from the URL.
	_, body = e.get("/?sort=added&dir=desc&q=status:done", nil)
	mustNotContain(t, "default sort", body, `name="sort"`)
	if got := headHref(t, body, "added"); got != "/?dir=asc&q=status%3Adone&sort=added" {
		t.Errorf("added href: %s", got)
	}
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestQueueSortFallsBackOnJunk(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	for _, q := range []string{
		"sort=id", "sort=created_at;DROP+TABLE+jobs", "sort=title,size", "sort=%28SELECT+1%29&dir=asc", "sort=progress", "sort=TITLE", "sort=&dir=", "sort[]=title",
	} {
		res, body := e.get("/?"+q, nil)
		if res.StatusCode != 200 {
			t.Errorf("?%s: %d", q, res.StatusCode)
		}
		want := "s4 s3 s2 s1"
		if strings.Contains(q, "dir=asc") {
			want = "s1 s2 s3 s4"
		}
		if got := order(t, body); got != want {
			t.Errorf("?%s: order %s, want %s", q, got, want)
		}
		if got := ariaSort(t, body, "added"); got == "none" {
			t.Errorf("?%s: added should be the sorted column", q)
		}
		mustNotContain(t, q, body, "DROP")
		if !strings.Contains(q, "dir=asc") {
			mustNotContain(t, q, body, `name="sort"`)
		}
	}
	// A bad direction on a good key uses that key's natural direction.
	_, body := e.get("/?sort=title&dir=sideways", nil)
	if ariaSort(t, body, "title") != "ascending" {
		t.Error("bad dir should fall back to the column's default")
	}
}

func TestQueueSortMenuAndFragment(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	res, frag := e.get("/?sort=size", map[string]string{"HX-Request": "true", "HX-Target": "jobs-results"})
	if res.StatusCode != 200 || strings.Contains(frag, "<html") {
		t.Fatalf("fragment: %d", res.StatusCode)
	}
	if ariaSort(t, frag, "size") != "descending" {
		t.Error("the fragment carries aria-sort")
	}
	mustContain(t, "menu", frag, `id="sort-menu"`, `role="menuitemradio" aria-checked="true" data-sort="size"`, `role="menuitemradio" aria-checked="false" data-sort="title"`,
		`data-sort="updated"`, `Last change`, `data-sort="size" data-dir="desc"`)
	// The button's name says what the table is sorted by.
	mustContain(t, "sort button", frag, `aria-label="Sort by Size, descending"`)
	// Keyboard users get real buttons in the header.
	mustContain(t, "header", frag, `<button type="button" class="pb-th-sort" data-sort="size"`)
}

func TestQueueSortKeepsPagingAndFilter(t *testing.T) {
	e := newEnv(t)
	for i := range 120 {
		e.jobs.Add(core.Job{Title: fmt.Sprintf("job %03d", i), Host: "example.com", Status: core.StatusDone, Request: core.Request{PageURL: "https://example.com/x"}})
	}
	e.login()
	_, body := e.get("/?sort=title&dir=asc", nil)
	mustContain(t, "pager", body, `href="/?dir=asc&amp;sort=title&amp;page=2"`, "job 000")
	_, body = e.get("/?sort=title&dir=desc&q=job&page=3", nil)
	mustContain(t, "page 3", body, `href="/?dir=desc&amp;q=job&amp;sort=title&amp;page=2"`, "101–120 of 120", "job 000", "job 019")
	mustNotContain(t, "page 3", body, "job 119")
	_, body = e.get("/?sort=title&dir=desc", nil)
	mustContain(t, "first page, descending", body, "job 119")
}

func TestQueueFilterKeysThroughThePage(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	for _, c := range []struct{ q, order string }{
		{"rule:slow", "s2"},
		{"-rule:default", "s2"},
		{"kind:dash", "s4"},
		{"-kind:dash", "s3 s2 s1"},
		{"size:>1k", "s4"},
		{"size:<1k", "s1"},
		{"-size:>1k", "s3 s2 s1"},
		{"-status:done", "s3 s2"},
		{"-host:b.tv", "s3 s2"},
		{"host:a.tv,c.tv", "s3 s2"},
		{"added:7d", "s4 s3 s2 s1"},
		{"added:>2020-01-01", "s4 s3 s2 s1"},
		{"added:<2020-01-01", ""},
		{"-added:7d", ""},
		{`"alpha" status:failed`, "s2"},
		{"-alpha", "s4 s3 s1"},
		{"tango zulu", ""},
		{`"inbox/zulu"`, "s4"},
	} {
		_, body := e.get("/?"+url.Values{"q": {c.q}}.Encode(), nil)
		if got := order(t, body); got != c.order {
			t.Errorf("q=%s: %q, want %q", c.q, got, c.order)
		}
	}
}

func TestQueueFilterHints(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	e.login()
	for _, c := range []struct{ q, hint, order string }{
		{"colour:red status:failed", "Unknown filter", "s2"},
		{"kind:mp4", "is not a kind", "s4 s3 s2 s1"},
		{"size:big status:done", "is not a size filter", "s4 s1"},
		{"added:soon", "is not a date filter", "s4 s3 s2 s1"},
		{"-host:*.tv status:done", "wildcards", "s4 s1"},
		{"status:bogus kind:dash", "is not a status", "s4"},
	} {
		_, body := e.get("/?"+url.Values{"q": {c.q}}.Encode(), nil)
		mustContain(t, c.q, body, c.hint)
		if got := order(t, body); got != c.order {
			t.Errorf("q=%s: %q, want %q (the rest of the query applies)", c.q, got, c.order)
		}
	}
	// A clean query has no hint, and the help is there to read.
	_, body := e.get("/?q=status:done", nil)
	mustNotContain(t, "clean", body, "Unknown filter", "is not a")
	mustContain(t, "help", body, `popovertarget="filter-help"`, `id="filter-help"`, "size:&gt;1g", "added:7d", "kind:hls", "rule:default")
}

func TestAPIListQuerySortAndNotes(t *testing.T) {
	e := newEnv(t)
	seedSorted(e)
	list := func(q string) (titles []string, total int, notes []string) {
		res, body := e.api("GET", "/api/v1/jobs"+q, "", nil)
		if res.StatusCode != 200 {
			t.Fatalf("list %s: %d %s", q, res.StatusCode, body)
		}
		var out struct {
			Jobs  []core.Job `json:"jobs"`
			Total int        `json:"total"`
			Notes []string   `json:"notes"`
		}
		decode(t, body, &out)
		for _, j := range out.Jobs {
			titles = append(titles, j.ID)
		}
		return titles, out.Total, out.Notes
	}
	for q, want := range map[string]string{
		"":                                  "s4 s3 s2 s1",
		"?sort=title&dir=asc":               "s2 s3 s1 s4",
		"?sort=size":                        "s4 s1 s3 s2",
		"?sort=size&dir=asc":                "s3 s2 s1 s4",
		"?sort=nope":                        "s4 s3 s2 s1",
		"?sort=id;DROP+TABLE+jobs&dir=asc":  "s1 s2 s3 s4",
		"?q=-status:done&sort=host":         "s3 s2",
		"?q=kind:dash":                      "s4",
		"?q=size:%3E1k+rule:default":        "s4",
		"?status=done&q=size:%3C1k":         "s1",
		"?status=done&q=status:failed":      "",
		"?status=done&q=status:done,failed": "s4 s1",
		"?host=b.tv&q=-size:%3E1k":          "s1",
		"?q=%22inbox/tango%22":              "s1",
	} {
		got, total, _ := list(q)
		if strings.Join(got, " ") != want || total != len(got) {
			t.Errorf("GET /api/v1/jobs%s = %v (total %d), want %s", q, got, total, want)
		}
	}
	_, total, notes := list("?q=colour:red+status:done")
	if total != 2 || len(notes) != 1 || !strings.Contains(notes[0], "Unknown filter") {
		t.Errorf("notes: total=%d %v", total, notes)
	}
	// Paging applies after the sort.
	got, total, _ := list("?sort=title&dir=asc&limit=2&offset=2")
	if strings.Join(got, " ") != "s1 s4" || total != 4 {
		t.Errorf("paged: %v %d", got, total)
	}
}
