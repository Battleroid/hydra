package web_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/web"
)

var jsonBlock = regexp.MustCompile(`(?s)<script type="application/json">(.*?)</script>`)

// seedBoard gives the pages something of each kind to show.
func seedBoard(e *env) {
	now := time.Now()
	end := now.Add(-time.Minute)
	e.lib.Put("Inbox/Sample done.mp4", []byte("0123456789abcdefghij"), now.Add(-time.Hour))
	e.lib.Put("Inbox/notes.html", []byte("<script>alert(1)</script>"), now)
	e.lib.Put("Clips/a#b/c d.mp4", []byte("x"), now)
	done := e.jobs.Add(core.Job{ID: "done1", Title: "Sample done", Host: "example.com", Status: core.StatusDone, Rule: "default", DestPath: "Inbox/Sample done.mp4", Size: 20, CreatedAt: now.Add(-time.Hour), EndedAt: &end,
		Request: core.Request{PageURL: "https://example.com/watch/1", Quality: core.Quality{MaxHeight: 720}},
		Resolved: &core.Resolved{Kind: core.KindHLS, URL: "https://cdn.example.com/a/master.m3u8", Ext: "mp4", Width: 1280, Height: 720, FPS: 30, Duration: 125, Resolver: "html:video-tag", Candidates: []core.Candidate{
			{URL: "https://cdn.example.com/a/master.m3u8", Source: "hint", Kind: "hls", Accepted: true, Reason: "best variant", Height: 720},
			{URL: "https://ads.example.com/p.mp4", Source: "browser", Reason: "looks like an ad"},
		}}})
	e.jobs.SetAttempts(done.ID, []core.Attempt{{JobID: done.ID, N: 1, StartedAt: now.Add(-time.Hour), EndedAt: &end, Resolver: "html:video-tag"}, {JobID: done.ID, N: 2, StartedAt: now.Add(-30 * time.Minute), Error: "boom <b>"}})
	e.jobs.SetLogs(done.ID, []core.LogLine{{JobID: done.ID, At: now, Level: "warn", Msg: "careful <img src=x>"}})
	e.jobs.Add(core.Job{ID: "fail1", Title: "Broken one", Host: "video.example.org", Status: core.StatusFailed, Error: "manifest returned 403", Request: core.Request{PageURL: "https://video.example.org/v/2"}, CreatedAt: now})
	e.jobs.Add(core.Job{ID: "act1", Title: "Running one", Host: "example.com", Status: core.StatusDownloading, Request: core.Request{PageURL: "https://example.com/v/3"}, CreatedAt: now,
		Progress: core.Progress{Stage: "downloading", Percent: 42, BytesDone: 42_000_000, BytesTotal: 100_000_000, SpeedBps: 3_000_000, ETASeconds: 20}})
}

func TestQueuePage(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	res, body := e.get("/", nil)
	if res.StatusCode != 200 {
		t.Fatalf("queue: %d", res.StatusCode)
	}
	mustContain(t, "queue", body,
		"Sample done", "Broken one", "Running one", `href="/jobs/done1"`,
		`data-status="failed"`, `data-status="downloading"`, `<progress class="pb-progressbar" max="100" value="42"`, "3 MB/s", "manifest returned 403",
		`data-stat="active"`, `class="pb-storage`, `id="add-dialog"`, `data-qf`, `data-bulkbar`, `data-job-action="retry"`, `data-job-action="delete-file"`,
		`name="q"`, `name="hidden"`, `/static/js/queue.js?v=`, `name="csrf-token"`)
	// The QueryFilter schema is data the script reads: it must be valid JSON offering only what the queue filters by.
	m := jsonBlock.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no QueryFilter schema block")
	}
	var schema struct {
		Keys []struct {
			Key    string   `json:"key"`
			Type   string   `json:"type"`
			Values []string `json:"values"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(m[1]), &schema); err != nil {
		t.Fatalf("schema is not JSON: %v\n%s", err, m[1])
	}
	var keys []string
	for _, k := range schema.Keys {
		keys = append(keys, k.Key)
	}
	if strings.Join(keys, ",") != "status,host,rule,kind,added,size" || len(schema.Keys[0].Values) < 9 || len(schema.Keys[3].Values) != 3 {
		t.Errorf("schema: %+v", schema)
	}
	// A finished file gets its "open" link, with the path escaped for a URL.
	mustContain(t, "open link", body, `href="/library/raw/Inbox/Sample%20done.mp4"`)
}

func TestQueueFilteringAndFragments(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	_, body := e.get("/?q=status:failed", nil)
	mustContain(t, "failed filter", body, "Broken one")
	mustNotContain(t, "failed filter", body, "Running one", "Sample done")
	_, body = e.get("/?"+url.Values{"q": {"host:example.com running"}}.Encode(), nil)
	mustContain(t, "host+text", body, "Running one")
	mustNotContain(t, "host+text", body, "Broken one", "Sample done")
	_, body = e.get("/?q=-status:done", nil)
	mustNotContain(t, "negated", body, "Sample done")
	_, body = e.get("/?q=status:bogus", nil)
	mustContain(t, "unknown status", body, "is not a status")
	_, body = e.get("/?q=status:done+-status:done", nil)
	mustContain(t, "contradiction", body, "No downloads match")
	// A filter with no matches says so instead of showing the empty-queue pitch.
	_, body = e.get("/?q=zzzzz", nil)
	mustContain(t, "no match", body, "No downloads match")
	mustNotContain(t, "no match", body, "Nothing in the queue")

	// htmx asking for the results gets the fragment, not the page.
	res, frag := e.get("/?q=status:failed", map[string]string{"HX-Request": "true", "HX-Target": "jobs-results"})
	if res.StatusCode != 200 || strings.Contains(frag, "<html") || !strings.Contains(frag, "Broken one") || strings.Contains(frag, `id="add-dialog"`) {
		t.Errorf("fragment: %d\n%s", res.StatusCode, clip(frag))
	}
	if !strings.Contains(res.Header.Get("Vary"), "HX-Request") {
		t.Errorf("Vary = %q", res.Header.Get("Vary"))
	}
	// Hidden jobs are opt-in.
	_ = e.jobs.SetHidden(ctxBG, "fail1", true)
	_, body = e.get("/", nil)
	mustNotContain(t, "hidden", body, "Broken one")
	_, body = e.get("/?hidden=1", nil)
	mustContain(t, "hidden shown", body, "Broken one", `data-job-action="unhide"`)
}

func TestQueuePaging(t *testing.T) {
	e := newEnv(t)
	for i := range 120 {
		e.jobs.Add(core.Job{Title: "job number " + strings.Repeat("x", i%3), Host: "example.com", Status: core.StatusDone, Request: core.Request{PageURL: "https://example.com/" + string(rune('a'+i%26))}})
	}
	e.login()
	_, body := e.get("/", nil)
	mustContain(t, "page 1", body, "1–50 of 120", `href="/?page=2"`)
	_, body = e.get("/?page=3", nil)
	mustContain(t, "page 3", body, "101–120 of 120")
	_, body = e.get("/?page=99", nil) // stale page number: the last page, not an empty table
	mustContain(t, "clamped", body, "101–120 of 120")
	_, body = e.get("/?q=job&page=2", nil)
	mustContain(t, "filter kept in the pager", body, `href="/?q=job&amp;page=3"`)
}

// Enter in a dialog's field presses the form's first submit button, so in a
// dialog that has to be the action, never Close or Cancel.
func TestDialogEnterSubmits(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	dialog := regexp.MustCompile(`(?s)<dialog\b.*?</dialog>`)
	button := regexp.MustCompile(`<button\b[^>]*>`)
	for page, want := range map[string]string{"/": "Add to queue", "/library": "Move"} {
		_, body := e.get(page, nil)
		d := dialog.FindString(body)
		if d == "" {
			t.Fatalf("%s: no dialog", page)
		}
		for _, loc := range button.FindAllStringIndex(d, -1) {
			if strings.Contains(d[loc[0]:loc[1]], `type="button"`) {
				continue
			}
			if !strings.HasPrefix(d[loc[1]:], want) {
				t.Errorf("%s: the first submit button is %s, want %q", page, d[loc[0]:loc[1]], want)
			}
			break
		}
	}
}

func TestEmptyQueue(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, body := e.get("/", nil)
	mustContain(t, "empty", body, "Nothing in the queue", "Add downloads")
}

func TestStatsFragment(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	res, body := e.get("/fragments/stats", nil)
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	mustContain(t, "stats", body, `id="queue-stats"`, `data-stat="done">1<`, `data-stat="failed">1<`, "pb-storage")
}

func TestAddFromTheForm(t *testing.T) {
	e := newEnv(t)
	e.login()
	res, _ := e.post("/jobs", url.Values{"urls": {"https://example.com/a\n\n  https://example.com/b  \nnot a url\nftp://example.com/x"}, "maxHeight": {"720"}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("add: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	list, total, _ := e.jobs.List(ctxBG, web.JobFilter{})
	if total != 2 {
		t.Fatalf("want 2 jobs, got %d", total)
	}
	for _, j := range list {
		if j.Request.Quality.MaxHeight != 720 {
			t.Errorf("max height lost: %+v", j.Request.Quality)
		}
	}
	// The result is told on the next page as a toast.
	_, body := e.get("/", nil)
	mustContain(t, "flash", body, `data-toast="warn"`, "Added 2, skipped 2")
	_, body = e.get("/", nil)
	mustNotContain(t, "flash is shown once", body, "data-toast=")
	// Bad input.
	if res, _ = e.post("/jobs", url.Values{"urls": {"https://example.com/z"}, "maxHeight": {"tall"}}, nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("bad height: %d", res.StatusCode)
	}
	if _, total, _ = e.jobs.List(ctxBG, web.JobFilter{}); total != 2 {
		t.Errorf("a bad max height still queued something: %d", total)
	}
	lines := strings.Repeat("https://example.com/x\n", 300)
	e.post("/jobs", url.Values{"urls": {lines}}, nil)
	if _, total, _ = e.jobs.List(ctxBG, web.JobFilter{}); total != 2 {
		t.Errorf("a 300-line paste queued %d jobs", total-2)
	}
}

func TestRowActionsAndBulk(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	hx := map[string]string{"HX-Request": "true"}
	res, body := e.post("/jobs/fail1/retry", nil, hx)
	if res.StatusCode != 200 || !strings.HasPrefix(strings.TrimSpace(body), "<tr") || !strings.Contains(body, `data-status="queued"`) {
		t.Errorf("retry row: %d %s", res.StatusCode, clip(body))
	}
	res, body = e.post("/jobs/act1/pause", nil, hx)
	if !strings.Contains(body, `data-status="paused"`) || !strings.Contains(body, `data-job-action="resume"`) {
		t.Errorf("pause row: %d %s", res.StatusCode, clip(body))
	}
	// A job that is already done cannot be cancelled: the page is told, nothing is swapped.
	res, body = e.post("/jobs/done1/cancel", nil, hx)
	if res.StatusCode != 200 || body != "" || !strings.Contains(res.Header.Get("HX-Trigger"), "hydra:toast") || res.Header.Get("HX-Reswap") != "none" {
		t.Errorf("failed action: %d %q trig=%q", res.StatusCode, body, res.Header.Get("HX-Trigger"))
	}
	res, body = e.post("/jobs/act1/hide", nil, hx)
	if res.StatusCode != 200 || body != "" {
		t.Errorf("hide drops the row: %d %q", res.StatusCode, body)
	}
	_, body = e.post("/jobs/act1/unhide?hidden=1", nil, hx)
	if !strings.Contains(body, "Running one") {
		t.Errorf("unhide: %s", clip(body))
	}
	// Not htmx: redirect back.
	if res, _ = e.post("/jobs/act1/cancel", nil, nil); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/jobs/act1" {
		t.Errorf("plain action: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ = e.post("/jobs/ghost/retry", nil, nil); res.StatusCode != 404 {
		t.Errorf("unknown job: %d", res.StatusCode)
	}
	if res, _ = e.post("/jobs/act1/explode", nil, nil); res.StatusCode != 400 {
		t.Errorf("unknown action: %d", res.StatusCode)
	}
	// Delete: the row goes; with the file when asked.
	res, body = e.post("/jobs/fail1/delete", nil, hx)
	if res.StatusCode != 200 || body != "" || e.jobs.Deleted["fail1"] {
		t.Errorf("delete: %d %q %v", res.StatusCode, body, e.jobs.Deleted)
	}
	e.post("/jobs/done1/delete-file", nil, hx)
	if !e.jobs.Deleted["done1"] {
		t.Error("delete-file must remove the file too")
	}

	// Bulk.
	a := e.seedJob("bulk a", core.StatusFailed)
	b := e.seedJob("bulk b", core.StatusCanceled)
	c := e.seedJob("bulk c", core.StatusQueued)
	res, body = e.post("/jobs/bulk", url.Values{"action": {"retry"}, "id": {a.ID, b.ID, c.ID, "ghost"}}, nil)
	var out struct {
		Done   int `json:"done"`
		Failed []struct{ ID, Error string }
	}
	decode(t, body, &out)
	if res.StatusCode != 200 || out.Done != 2 || len(out.Failed) != 2 {
		t.Errorf("bulk: %d %s", res.StatusCode, body)
	}
	if res, _ = e.post("/jobs/bulk", url.Values{"action": {"explode"}, "id": {a.ID}}, nil); res.StatusCode != 400 {
		t.Errorf("bulk bad action: %d", res.StatusCode)
	}
	if res, _ = e.post("/jobs/bulk", url.Values{"action": {"retry"}}, nil); res.StatusCode != 400 {
		t.Errorf("bulk no ids: %d", res.StatusCode)
	}
}

func TestJobDetailPage(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	res, body := e.get("/jobs/done1", nil)
	if res.StatusCode != 200 {
		t.Fatalf("detail: %d", res.StatusCode)
	}
	mustContain(t, "detail", body,
		"Sample done", `id="job-parts"`, `id="job-head"`, `data-status="done"`,
		"1280×720 @ 30 fps", "2:05", "html:video-tag", "hls · .mp4", "default", "Inbox/Sample done.mp4",
		// the candidates, with the why
		"Candidates", "1 accepted of 2", "picked", "rejected", "looks like an ad", "best variant",
		// the attempts
		"Attempt 1", "Attempt 2", "boom &lt;b&gt;",
		// the log, escaped
		`data-log`, "careful &lt;img src=x&gt;", `data-level="warn"`,
		// the player, from the library, through the kit's player
		`data-player`, `<video src="/library/raw/Inbox/Sample%20done.mp4"`, `/js/job.js?v=`,
		`data-copy-value="https://cdn.example.com/a/master.m3u8"`)
	mustNotContain(t, "detail escaping", body, "<img src=x>", "boom <b>")
	mustNotContain(t, "no <video controls>: the kit's player draws the controls", body, " controls")

	_, body = e.get("/jobs/fail1", nil)
	mustContain(t, "failed", body, "This download failed", "manifest returned 403", `data-job-action="retry"`)
	mustNotContain(t, "failed", body, "<video")

	_, body = e.get("/jobs/act1", nil)
	mustContain(t, "active", body, "data-prog-bar", `value="42"`, "42 MB of 100 MB", `data-job-action="pause"`, `data-job-action="cancel"`)

	if res, _ = e.get("/jobs/ghost", nil); res.StatusCode != 404 {
		t.Errorf("unknown job: %d", res.StatusCode)
	}
	// The pieces the live page swaps.
	for _, p := range []string{"/jobs/done1/parts", "/jobs/done1/info", "/jobs/done1/player", "/jobs/done1/row"} {
		res, frag := e.get(p, nil)
		if res.StatusCode != 200 || strings.Contains(frag, "<html") {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	// The file is gone from the library: say so rather than showing a player that cannot play.
	_ = e.lib.Remove("Inbox/Sample done.mp4")
	_, body = e.get("/jobs/done1", nil)
	mustContain(t, "file gone", body, "no longer in the library")
	mustNotContain(t, "file gone", body, "<video")
	// Header actions answer with the new parts.
	res, body = e.post("/jobs/fail1/retry", nil, map[string]string{"HX-Request": "true", "HX-Target": "job-parts"})
	if res.StatusCode != 200 || !strings.Contains(body, `id="job-head"`) || !strings.Contains(body, `data-status="queued"`) {
		t.Errorf("header action: %d %s", res.StatusCode, clip(body))
	}
	res, _ = e.post("/jobs/fail1/delete", nil, map[string]string{"HX-Request": "true", "HX-Target": "job-parts"})
	if res.Header.Get("HX-Redirect") != "/" {
		t.Errorf("deleting from the detail page goes back to the queue: %q", res.Header.Get("HX-Redirect"))
	}
}

func TestLibraryPage(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	res, body := e.get("/library", nil)
	if res.StatusCode != 200 {
		t.Fatalf("library: %d", res.StatusCode)
	}
	mustContain(t, "library", body, "pb-files", `data-kind="folder"`, "Inbox", "Clips", `data-href="/library?path=Inbox"`, `data-lib-action="move"`, `id="move-dialog"`, `data-lib-tree`, `data-fpreview`)
	_, body = e.get("/library?path=Inbox", nil)
	mustContain(t, "inbox", body, "Sample done.mp4", "notes.html", `data-href="/library/raw/Inbox/Sample%20done.mp4"`, `data-download="/library/raw/Inbox/Sample%20done.mp4?dl=1"`, `data-path="Inbox/notes.html"`, "20 B", "aria-current")
	// A name with characters that matter in URLs round-trips.
	_, body = e.get("/library?"+url.Values{"path": {"Clips/a#b"}}.Encode(), nil)
	mustContain(t, "odd names", body, `data-href="/library/raw/Clips/a%23b/c%20d.mp4"`)
	// Folders come first.
	_, body = e.get("/library", nil)
	if strings.Index(body, `data-name="Clips"`) > strings.Index(body, `data-name="Inbox"`) {
		t.Error("alphabetical order within kinds")
	}
	// The Library's own verdicts reach the page: escaping the root is its decision, and the handler passes it on.
	for _, p := range []string{"/library?path=..", "/library?path=a/../../etc", "/library?path=%2e%2e%2f%2e%2e", "/library?path=Inbox/%2e%2e"} {
		if res, _ = e.get(p, nil); res.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s: %d, want 400 from the Library's ErrInvalid", p, res.StatusCode)
		}
	}
	if res, _ = e.get("/library?path=nowhere", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("missing folder: %d", res.StatusCode)
	}
}

func TestLibraryMoveAndDelete(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	res, _ := e.post("/library/move", url.Values{"from": {"Inbox/notes.html"}, "to": {"Archive/2026/notes.html"}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/library?path=Archive%2F2026" {
		t.Fatalf("move: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if _, err := e.lib.Stat("Archive/2026/notes.html"); err != nil {
		t.Errorf("not moved: %v", err)
	}
	// The Library refuses to overwrite, and escaping: both come back as a message, not a 500.
	for name, form := range map[string]url.Values{
		"overwrite": {"from": {"Inbox/Sample done.mp4"}, "to": {"Clips/a#b/c d.mp4"}},
		"escape":    {"from": {"Inbox/Sample done.mp4"}, "to": {"../../etc/x"}},
		"missing":   {"from": {"Inbox/ghost.mp4"}, "to": {"x.mp4"}},
		"empty":     {"from": {""}, "to": {"x"}},
	} {
		res, _ = e.post("/library/move", form, nil)
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
		_, body := e.get("/", nil)
		mustContain(t, name, body, `data-toast="down"`)
	}
	if _, err := e.lib.Stat("Inbox/Sample done.mp4"); err != nil {
		t.Errorf("a refused move changed the library: %v", err)
	}
	// Delete.
	// A folder with files in it is only taken when the person confirmed it (recursive=1).
	res, _ = e.post("/library/delete", url.Values{"path": {"Clips/a#b"}, "back": {"Inbox"}}, nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Errorf("delete non-empty: %d", res.StatusCode)
	}
	if _, err := e.lib.Stat("Clips/a#b/c d.mp4"); err != nil {
		t.Fatal("a folder with files went without recursive=1")
	}
	res, _ = e.post("/library/delete", url.Values{"path": {"Clips/a#b", "Inbox/Sample done.mp4"}, "back": {"Inbox"}, "recursive": {"1"}}, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/library?path=Inbox" {
		t.Errorf("delete: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if _, err := e.lib.Stat("Clips/a#b/c d.mp4"); err == nil {
		t.Error("the folder survived")
	}
	res, _ = e.post("/library/delete", url.Values{"path": {"../../etc/passwd"}}, nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Errorf("delete escape: %d", res.StatusCode)
	}
	_, body := e.get("/", nil)
	mustContain(t, "refused", body, `data-toast="down"`)
}

func TestLibraryRaw(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	// Range requests, for seeking in the player.
	res, body := e.get("/library/raw/Inbox/Sample%20done.mp4", map[string]string{"Range": "bytes=5-9"})
	if res.StatusCode != http.StatusPartialContent || body != "56789" || res.Header.Get("Content-Range") != "bytes 5-9/20" {
		t.Errorf("range: %d %q %q", res.StatusCode, body, res.Header.Get("Content-Range"))
	}
	if res.Header.Get("Content-Type") != "video/mp4" || res.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("headers: %v", res.Header)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") || strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src") {
		t.Errorf("served user content needs nosniff and its own locked-down CSP: %v", res.Header)
	}
	res, body = e.get("/library/raw/Inbox/Sample%20done.mp4", nil)
	if res.StatusCode != 200 || body != "0123456789abcdefghij" || res.Header.Get("Content-Disposition") != "" {
		t.Errorf("plain get: %d %q cd=%q", res.StatusCode, body, res.Header.Get("Content-Disposition"))
	}
	res, _ = e.get("/library/raw/Inbox/Sample%20done.mp4?dl=1", nil)
	if cd := res.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "Sample done.mp4") {
		t.Errorf("?dl=1: %q", cd)
	}
	// Anything that is not media is a download, whatever it says it is: an HTML file must never render on this origin.
	res, _ = e.get("/library/raw/Inbox/notes.html", nil)
	if !strings.HasPrefix(res.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("a download must also be sandboxed: %q", res.Header.Get("Content-Security-Policy"))
	}
	if res.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("html file: type=%q cd=%q", res.Header.Get("Content-Type"), res.Header.Get("Content-Disposition"))
	}
	// The library's verdicts pass through.
	if res, _ = e.get("/library/raw/%2e%2e/%2e%2e/etc/passwd", nil); res.StatusCode != 400 && res.StatusCode != 404 && res.StatusCode != 301 {
		t.Errorf("escape: %d", res.StatusCode)
	}
	if res, _ = e.get("/library/raw/Inbox/%2e%2e/x", nil); res.StatusCode == 200 {
		t.Errorf("escape through an encoded segment: %d", res.StatusCode)
	}
	if res, _ = e.get("/library/raw/Inbox", nil); res.StatusCode != 400 {
		t.Errorf("a folder: %d", res.StatusCode)
	}
	if res, _ = e.get("/library/raw/Inbox/ghost.mp4", nil); res.StatusCode != 404 {
		t.Errorf("missing: %d", res.StatusCode)
	}
	// Bearer clients can download too; strangers cannot.
	if res, body = e.api("GET", "/library/raw/Inbox/Sample%20done.mp4", "", nil); res.StatusCode != 200 || body != "0123456789abcdefghij" {
		t.Errorf("token download: %d", res.StatusCode)
	}
}

func TestRulesPage(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, body := e.get("/rules", nil)
	mustContain(t, "rules", body, `pb-code__input`, `data-rules-wrap`, `data-rules-snippet="title"`, "How a rule is chosen", "example-clips", `hx-post="/rules/preview"`, `hx-trigger="load, input changed delay:400ms"`, `name="url"`, `name="ext"`, `name="height"`, `/js/rules.js?v=`)

	// Saving: invalid text keeps what was typed and says why; nothing is written.
	bad := "rules:\n\t- name: x\n"
	res, body := e.post("/rules", url.Values{"text": {bad}}, nil)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid save: %d", res.StatusCode)
	}
	mustContain(t, "invalid save", body, "The rules were not saved", "line 2", "tabs are not allowed", "- name: x")
	if live, _ := e.deps.Rules.Text(); strings.Contains(live, "- name: x") {
		t.Error("an invalid rule file was saved")
	}
	good := "rules:\n  - name: everything\n    dest: \"All/{title}.{ext}\"\n"
	if res, _ = e.post("/rules", url.Values{"text": {good}}, nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d", res.StatusCode)
	}
	if live, _ := e.deps.Rules.Text(); live != good {
		t.Errorf("saved %q", live)
	}
	_, body = e.get("/rules", nil)
	mustContain(t, "after save", body, "everything", "Rules saved")
	// Size cap.
	if res, _ = e.post("/rules", url.Values{"text": {strings.Repeat("# x\n", 100_000)}}, nil); res.StatusCode != http.StatusBadRequest {
		t.Errorf("oversized rules: %d", res.StatusCode)
	}
}

func TestRulesPreview(t *testing.T) {
	e := newEnv(t)
	e.login()
	hx := map[string]string{"HX-Request": "true"}
	form := func(text string) url.Values {
		return url.Values{"text": {text}, "url": {"https://www.example.com/watch/9"}, "title": {"My clip"}, "ext": {".mkv"}, "height": {"1080"}}
	}
	// Unsaved text is what is tested, and the answer shows the rule, the path and the captures.
	res, body := e.post("/rules/preview", form("rules:\n  - name: draft\n    host: \"*.example.com\"\n    dest: \"Draft/{height}p/{title}.{ext}\"\n"), hx)
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	mustContain(t, "preview", body, "draft", "Draft/1080p/My clip.mkv", "host", "www.example.com")
	mustNotContain(t, "fragment", body, "<html")
	// A validation error is an answer (200 so htmx swaps it).
	res, body = e.post("/rules/preview", form("rules:\n\t- name: x\n"), hx)
	if res.StatusCode != 200 {
		t.Errorf("rule error must be 200: %d", res.StatusCode)
	}
	mustContain(t, "error", body, "Cannot test", "tabs are not allowed")
	// Nothing matched.
	_, body = e.post("/rules/preview", form("rules:\n  - name: only-b\n    host: \"b.example\"\n    dest: \"B/{title}\"\n"), hx)
	mustContain(t, "no match", body, "no rule matched")
	// An unknown variable in a template is the engine's error.
	_, body = e.post("/rules/preview", form("rules:\n  - name: odd\n    dest: \"{nonsense}\"\n"), hx)
	mustContain(t, "unknown variable", body, "unknown variable")
	// Empty editor, bad URL.
	_, body = e.post("/rules/preview", form("   \n"), hx)
	mustContain(t, "empty", body, "The editor is empty")
	f := form("rules:\n  - name: a\n    dest: x\n")
	f.Set("url", "javascript:alert(1)")
	_, body = e.post("/rules/preview", f, hx)
	mustContain(t, "bad url", body, "absolute http or https URL")
	// Rule text and captures are text, never markup.
	_, body = e.post("/rules/preview", func() url.Values {
		v := form("rules:\n  - name: \"<b>x</b>\"\n    dest: \"y\"\n")
		return v
	}(), hx)
	mustNotContain(t, "escaping", body, "<b>x</b>")
}

func TestSettingsAndTokens(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, body := e.get("/settings", nil)
	mustContain(t, "settings", body, "API tokens", "from environment", "HYDRA_API_TOKENS", "ffmpeg 7.1.1", "2026.11.04", "connected", "/downloads", "3 total · 2 per host",
		`href="http://hydra.test/userscript/hydra.user.js"`, "Install userscript")
	mustNotContain(t, "env token is not revocable", body, `/settings/tokens/env/revoke`)

	res, body := e.post("/settings/tokens", url.Values{"name": {"my laptop"}}, nil)
	if res.StatusCode != 200 {
		t.Fatalf("create: %d", res.StatusCode)
	}
	m := regexp.MustCompile(`value="(hyd_[0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("the plaintext is shown once:\n%s", clip(body))
	}
	plain := m[1]
	mustContain(t, "created", body, "Copy your new token now", "my laptop", "data-copy")
	if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("a page with a secret must not be cached: %q", cc)
	}
	// ...and never again.
	_, body = e.get("/settings", nil)
	mustNotContain(t, "second view", body, plain)
	mustContain(t, "listed by prefix", body, "my laptop", plain[:8])
	// It works as a bearer token.
	if r, _ := e.api("GET", "/api/v1/jobs", "", map[string]string{"Authorization": "Bearer " + plain}); r.StatusCode != 200 {
		t.Errorf("new token: %d", r.StatusCode)
	}
	// Revoke.
	toks, _ := e.deps.Tokens.List(ctxBG)
	var id string
	for _, tk := range toks {
		if tk.Name == "my laptop" {
			id = tk.ID
		}
	}
	if res, _ = e.post("/settings/tokens/"+id+"/revoke", nil, nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	if r, _ := e.api("GET", "/api/v1/jobs", "", map[string]string{"Authorization": "Bearer " + plain}); r.StatusCode != 401 {
		t.Errorf("revoked token still works: %d", r.StatusCode)
	}
	if res, _ = e.post("/settings/tokens/"+id+"/revoke", nil, nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("revoking twice: %d", res.StatusCode)
	}
	if res, _ = e.post("/settings/tokens", url.Values{"name": {"  "}}, nil); res.StatusCode != http.StatusBadRequest {
		t.Errorf("blank name: %d", res.StatusCode)
	}
}

func TestUserscriptAndHealth(t *testing.T) {
	e := newEnv(t)
	res, body := e.get("/userscript/hydra.user.js", nil) // public: no login
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	mustContain(t, "userscript", body, `const SERVER = "http://hydra.test";`, "==UserScript==")
	mustNotContain(t, "userscript", body, "{{SERVER_URL}}")
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") || res.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("headers: type=%q cache=%q", ct, res.Header.Get("Cache-Control"))
	}
	res, body = e.get("/healthz", nil)
	if res.StatusCode != 200 || strings.TrimSpace(body) != "ok" {
		t.Errorf("healthz: %d %q", res.StatusCode, body)
	}
	// Without a PublicURL the request's own origin is used.
	e2 := newEnv(t, func(d *web.Deps) { d.PublicURL = "" })
	_, body = e2.get("/userscript/hydra.user.js", nil)
	mustContain(t, "derived origin", body, `const SERVER = "`+e2.ts.URL+`";`)
	// Trailing slash in PublicURL does not double up.
	e3 := newEnv(t, func(d *web.Deps) { d.PublicURL = "http://hydra.test/" })
	_, body = e3.get("/userscript/hydra.user.js", nil)
	mustContain(t, "trailing slash", body, `const SERVER = "http://hydra.test";`)
}

// Every HTML page and fragment is served with the strict policy and the
// other security headers.
func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	e.login()
	pages := []string{"/", "/login", "/jobs/done1", "/jobs/done1/parts", "/jobs/done1/row", "/jobs/done1/player", "/library", "/library?path=Inbox", "/rules", "/settings", "/fragments/stats", "/nowhere", "/healthz", "/static/css/app.css"}
	for _, p := range pages {
		res, _ := e.get(p, nil)
		csp := res.Header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP %q lacks %q", p, csp, want)
			}
		}
		if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "*") {
			t.Errorf("%s: loose CSP %q", p, csp)
		}
		for h, want := range map[string]string{"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "same-origin"} {
			if res.Header.Get(h) != want {
				t.Errorf("%s: %s = %q", p, h, res.Header.Get(h))
			}
		}
		if res.StatusCode != http.StatusSeeOther && strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") && res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: HTML must not be cached: %q", p, res.Header.Get("Cache-Control"))
		}
	}
	// Errors are pages too.
	res, body := e.get("/nowhere", nil)
	if res.StatusCode != 404 || !strings.Contains(body, "Not found") {
		t.Errorf("404: %d", res.StatusCode)
	}
}

func TestStaticAssets(t *testing.T) {
	e := newEnv(t)
	_, page := e.get("/login", nil)
	m := regexp.MustCompile(`/static/css/app\.css\?v=[0-9a-f]+`).FindString(page)
	if m == "" {
		t.Fatal("assets are referenced with a content hash")
	}
	res, _ := e.get(m, nil)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") {
		t.Errorf("hashed asset: %d %v", res.StatusCode, res.Header)
	}
	if res, _ = e.get("/static/css/app.css", nil); res.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("unhashed asset must revalidate: %q", res.Header.Get("Cache-Control"))
	}
	for _, p := range []string{"/static/vendor/VENDOR.md", "/static/vendor/patchbay/LICENSE", "/static/nothing.js", "/static/../service.go", "/static/js/"} {
		if res, _ = e.get(p, nil); res.StatusCode != 404 && res.StatusCode/100 != 3 {
			t.Errorf("GET %s: %d", p, res.StatusCode)
		}
	}
	for _, p := range []string{"/static/js/app.js", "/static/vendor/patchbay/patchbay.mjs", "/static/vendor/patchbay/fonts/ObelMono-VF.woff2", "/static/vendor/htmx/htmx.min.js"} {
		res, _ = e.get(p, nil)
		if res.StatusCode != 200 {
			t.Errorf("GET %s: %d", p, res.StatusCode)
		}
	}
}

// Rendering every page with awkward data: markup in titles and URLs must come out as text.
func TestMarkupInDataIsEscaped(t *testing.T) {
	e := newEnv(t)
	evil := `<script>alert(1)</script>"><img src=x onerror=alert(2)>`
	e.jobs.Add(core.Job{ID: "evil1", Title: evil, Host: "example.com", Status: core.StatusFailed, Error: evil, DestPath: evil, Request: core.Request{PageURL: "https://example.com/" + "?q=" + url.QueryEscape(evil)}})
	e.lib.Put("a/"+evil+".mp4", []byte("x"), time.Now())
	e.login()
	for _, p := range []string{"/", "/jobs/evil1", "/jobs/evil1/row", "/library?path=a"} {
		res, body := e.get(p, nil)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", p, res.StatusCode)
			continue
		}
		mustNotContain(t, p, body, "<script>alert", "<img src=x", `onerror=alert(2)>`)
	}
}

func TestLibraryPaneTreeAndTally(t *testing.T) {
	e := newEnv(t)
	seedBoard(e)
	now := time.Now()
	e.lib.Put("Clips/b/one.mp4", []byte("12345"), now)
	e.lib.Put("Clips/b/two.mp4", []byte("123"), now)
	e.lib.Put("Clips/b/deep/three.mp4", []byte("1"), now)
	e.lib.Put("Clips/busy/.hydra-job1/part.ts", []byte("p"), now)
	e.login()

	// One folder is one fragment: the pane, not the page.
	res, body := e.get("/library/folder?path=Clips%2Fb", map[string]string{"HX-Request": "true"})
	if res.StatusCode != 200 || strings.Contains(body, "<html") {
		t.Fatalf("folder fragment: %d", res.StatusCode)
	}
	mustContain(t, "pane", body, `data-lib-path="Clips/b"`, `data-name="one.mp4"`, `data-pkind="video"`, "1 folder · 2 files")

	// The tree loads one level at a time.
	_, body = e.get("/library/tree?path=Clips", nil)
	mustContain(t, "tree", body, `data-path="Clips/b"`, `data-path="Clips/busy"`, `data-lazy`)
	if strings.Contains(body, "one.mp4") {
		t.Error("the tree lists files")
	}
	// A page load opens the way down to the folder it shows.
	_, body = e.get("/library?path=Clips%2Fb", nil)
	mustContain(t, "page tree", body, `data-path="Clips" aria-expanded="true"`, `data-path="Clips/b" aria-selected="true"`)

	// The confirmation's numbers.
	res, body = e.get("/library/tally?path=Clips%2Fb&path=Inbox%2Fnotes.html", nil)
	if res.StatusCode != 200 {
		t.Fatalf("tally: %d %s", res.StatusCode, body)
	}
	var got struct {
		Files, Dirs int
		Bytes       int64
		Busy        bool
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Files != 4 || got.Dirs != 2 || got.Bytes != 5+3+1+25 || got.Busy {
		t.Errorf("tally = %+v", got)
	}
	_, body = e.get("/library/tally?path=Clips%2Fbusy", nil)
	mustContain(t, "busy", body, `"busy":true`)
	for _, q := range []string{"", "?path=..%2Fx", "?path=nowhere"} {
		if res, _ = e.get("/library/tally"+q, nil); res.StatusCode < 400 {
			t.Errorf("tally%s: %d", q, res.StatusCode)
		}
	}

	// htmx delete answers with the refreshed pane and a toast.
	hx := map[string]string{"HX-Request": "true"}
	res, body = e.post("/library/delete", url.Values{"path": {"Clips/b"}, "back": {"Clips"}, "recursive": {"1"}}, hx)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("HX-Trigger"), "Deleted 1 item") || !strings.Contains(body, `data-lib-path="Clips"`) || strings.Contains(body, `data-name="b"`) {
		t.Errorf("hx delete: %d trig=%q", res.StatusCode, res.Header.Get("HX-Trigger"))
	}
	if _, err := e.lib.Stat("Clips/b/deep/three.mp4"); err == nil {
		t.Error("recursive delete left files behind")
	}
	// A folder with a download in it is refused with the reason, and nothing is swapped.
	res, body = e.post("/library/delete", url.Values{"path": {"Clips/busy"}, "back": {"Clips"}, "recursive": {"1"}}, hx)
	if res.StatusCode != 200 || res.Header.Get("HX-Reswap") != "none" || body != "" || !strings.Contains(res.Header.Get("HX-Trigger"), "still writing") {
		t.Errorf("busy delete: %d reswap=%q trig=%q", res.StatusCode, res.Header.Get("HX-Reswap"), res.Header.Get("HX-Trigger"))
	}
	if _, err := e.lib.Stat("Clips/busy/.hydra-job1/part.ts"); err != nil {
		t.Error("a busy folder was deleted")
	}
	// The root cannot go, with or without the flag.
	for _, p := range []string{"", "."} {
		res, _ = e.post("/library/delete", url.Values{"path": {p}, "recursive": {"1"}}, hx)
		if res.Header.Get("HX-Reswap") != "none" {
			t.Errorf("deleting %q was not refused", p)
		}
	}
	// A failed move keeps the page and its dialog.
	res, body = e.post("/library/move", url.Values{"from": {"Inbox/ghost.mp4"}, "to": {"x.mp4"}, "back": {"Inbox"}}, hx)
	if res.Header.Get("HX-Reswap") != "none" || body != "" {
		t.Errorf("failed move: %d reswap=%q", res.StatusCode, res.Header.Get("HX-Reswap"))
	}
}
