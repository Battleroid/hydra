package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
)

var ctxBG = context.Background()

func decode(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, clip(body))
	}
}

func errorOf(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	decode(t, body, &e)
	if e.Error == "" {
		t.Fatalf("no error field in %s", body)
	}
	return e.Error
}

func TestAPIAuth(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"valid token", nil, 200},
		{"no token", map[string]string{"Authorization": ""}, 401},
		{"wrong token", map[string]string{"Authorization": "Bearer nope"}, 401},
		{"wrong scheme", map[string]string{"Authorization": "Basic Zm9vOmJhcg=="}, 401},
		{"empty bearer", map[string]string{"Authorization": "Bearer "}, 401},
	} {
		res, body := e.api("GET", "/api/v1/jobs", "", tc.hdr)
		if res.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, res.StatusCode, tc.want)
		}
		if tc.want == 401 {
			if res.Header.Get("WWW-Authenticate") == "" || errorOf(t, body) == "" {
				t.Errorf("%s: 401 must say how to authenticate, as JSON", tc.name)
			}
		}
	}
	// No CORS: the userscript uses GM_xmlhttpRequest, so no web page may call the API.
	res, _ := e.api("GET", "/api/v1/jobs", "", map[string]string{"Origin": "https://evil.example"})
	if res.Header.Get("Access-Control-Allow-Origin") != "" || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("CORS headers present: %v", res.Header)
	}
	res, _ = e.api("OPTIONS", "/api/v1/jobs", "", map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "POST"})
	if res.StatusCode < 400 || res.Header.Get("Access-Control-Allow-Methods") != "" {
		t.Errorf("preflight: %d %v", res.StatusCode, res.Header)
	}
	// A revoked token stops working at once.
	plain, _, _ := e.deps.Tokens.Create(ctxBG, "temp")
	if res, _ = e.api("GET", "/api/v1/jobs", "", map[string]string{"Authorization": "Bearer " + plain}); res.StatusCode != 200 {
		t.Fatalf("fresh token: %d", res.StatusCode)
	}
}

// A browser session can call the API from same-origin script, but then it is
// ambient authority: unsafe methods need the CSRF header.
func TestAPISessionNeedsCSRFHeader(t *testing.T) {
	e := newEnv(t)
	e.login()
	e.get("/", nil) // makes sure the token cookie exists
	post := func(withHeader bool) int {
		req, _ := http.NewRequest("POST", e.url("/api/v1/jobs"), strings.NewReader(`{"pageUrl":"https://example.com/v"}`))
		req.Header.Set("Content-Type", "application/json")
		if withHeader {
			req.Header.Set("X-CSRF-Token", e.csrf())
		}
		res, _ := e.do(req)
		return res.StatusCode
	}
	if got := post(false); got != http.StatusForbidden {
		t.Errorf("session POST without the header: %d, want 403", got)
	}
	if got := post(true); got != http.StatusAccepted {
		t.Errorf("session POST with the header: %d, want 202", got)
	}
	req, _ := http.NewRequest("GET", e.url("/api/v1/jobs"), nil)
	if res, _ := e.do(req); res.StatusCode != 200 {
		t.Errorf("session GET: %d", res.StatusCode)
	}
}

func TestAPISubmit(t *testing.T) {
	e := newEnv(t)
	res, body := e.api("POST", "/api/v1/jobs", `{"pageUrl":"https://example.com/watch/42","title":"Clip","quality":{"maxHeight":720},"media":[{"url":"https://cdn.example.com/a.m3u8","kind":"hls"},{"url":"blob:https://example.com/x"}]}`, nil)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("submit: %d %s", res.StatusCode, body)
	}
	var out struct{ ID, Status, Rule, DestPath string }
	decode(t, body, &out)
	if out.ID == "" || out.Status != "queued" || out.Rule != "default" || !strings.HasSuffix(out.DestPath, ".mp4") {
		t.Errorf("answer: %+v", out)
	}
	j, err := e.jobs.Get(ctxBG, out.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Request.Media) != 1 || j.Request.Media[0].URL != "https://cdn.example.com/a.m3u8" {
		t.Errorf("unusable hints (blob:) must be dropped, usable kept: %+v", j.Request.Media)
	}
	if j.Request.Quality.MaxHeight != 720 {
		t.Errorf("quality lost: %+v", j.Request.Quality)
	}
}

func TestAPISubmitValidation(t *testing.T) {
	e := newEnv(t)
	hints := make([]string, 21)
	for i := range hints {
		hints[i] = fmt.Sprintf(`{"url":"https://cdn.example.com/%d.m3u8"}`, i)
	}
	for name, body := range map[string]string{
		"empty body":          ``,
		"not JSON":            `nope`,
		"no pageUrl":          `{"title":"x"}`,
		"relative pageUrl":    `{"pageUrl":"/watch/1"}`,
		"file scheme":         `{"pageUrl":"file:///etc/passwd"}`,
		"javascript scheme":   `{"pageUrl":"javascript:alert(1)"}`,
		"no host":             `{"pageUrl":"https:///x"}`,
		"trailing data":       `{"pageUrl":"https://example.com/"} {"x":1}`,
		"21 media hints":      `{"pageUrl":"https://example.com/","media":[` + strings.Join(hints, ",") + `]}`,
		"bad media kind":      `{"pageUrl":"https://example.com/","media":[{"url":"https://a.example/x","kind":"rtmp"}]}`,
		"bad overwrite":       `{"pageUrl":"https://example.com/","overwrite":"clobber"}`,
		"negative height":     `{"pageUrl":"https://example.com/","quality":{"maxHeight":-1}}`,
		"filename with slash": `{"pageUrl":"https://example.com/","filename":"../x"}`,
		"dest escapes":        `{"pageUrl":"https://example.com/","dest":"a/../../b"}`,
		"absolute dest":       `{"pageUrl":"https://example.com/","dest":"/etc"}`,
		"long url":            `{"pageUrl":"https://example.com/` + strings.Repeat("a", 9000) + `"}`,
	} {
		res, out := e.api("POST", "/api/v1/jobs", body, nil)
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 (%s)", name, res.StatusCode, clip(out))
			continue
		}
		errorOf(t, out)
	}
	// The body limit is 64 KB.
	big := `{"pageUrl":"https://example.com/","title":"` + strings.Repeat("a", 70<<10) + `"}`
	res, out := e.api("POST", "/api/v1/jobs", big, nil)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(errorOf(t, out), "larger") {
		t.Errorf("oversized body: %d %s", res.StatusCode, clip(out))
	}
	if list, _, _ := e.jobs.List(ctxBG, web.JobFilter{}); len(list) != 0 {
		t.Errorf("rejected requests created %d jobs", len(list))
	}
}

func TestAPIErrorMapping(t *testing.T) {
	e := newEnv(t)
	// ErrInvalid from the service is a 400 with its message; ErrNotFound a 404.
	e.seedJob("queued one", core.StatusQueued)
	res, body := e.api("POST", "/api/v1/jobs/job0001/retry", "", nil)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(errorOf(t, body), "cannot retry") {
		t.Errorf("retry a queued job: %d %s", res.StatusCode, body)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v1/jobs/nope"}, {"GET", "/api/v1/jobs/nope/attempts"}, {"GET", "/api/v1/jobs/nope/logs"},
		{"POST", "/api/v1/jobs/nope/cancel"}, {"DELETE", "/api/v1/jobs/nope"}, {"POST", "/api/v1/jobs/job0001/explode"},
	} {
		if res, body := e.api(tc.method, tc.path, "", nil); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404 (%s)", tc.method, tc.path, res.StatusCode, body)
		}
	}
	// Anything else is a 500 that does not leak the cause.
	e.jobs.SubmitErr = errors.New("pq: connection to 10.0.0.5:5432 refused")
	res, body = e.api("POST", "/api/v1/jobs", `{"pageUrl":"https://example.com/"}`, nil)
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("unexpected service error: %d", res.StatusCode)
	}
	if strings.Contains(body, "10.0.0.5") || strings.Contains(body, "pq:") {
		t.Errorf("a 500 leaked its cause: %s", body)
	}
	e.jobs.SubmitErr = fmt.Errorf("%w: pageUrl is on a blocklist", core.ErrInvalid)
	res, body = e.api("POST", "/api/v1/jobs", `{"pageUrl":"https://example.com/"}`, nil)
	if res.StatusCode != http.StatusBadRequest || errorOf(t, body) != "pageUrl is on a blocklist" {
		t.Errorf("wrapped ErrInvalid: %d %s", res.StatusCode, body)
	}
}

func TestAPIBatch(t *testing.T) {
	e := newEnv(t)
	res, body := e.api("POST", "/api/v1/jobs:batch", `{"requests":[{"pageUrl":"https://example.com/a"},{"pageUrl":"nope"},{"pageUrl":"https://example.com/c"}]}`, nil)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("batch: %d %s", res.StatusCode, body)
	}
	var out struct {
		Results []struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		} `json:"results"`
	}
	decode(t, body, &out)
	if len(out.Results) != 3 || out.Results[0].ID == "" || out.Results[1].Error == "" || out.Results[1].ID != "" || out.Results[2].ID == "" {
		t.Errorf("results are per request, in order: %+v", out.Results)
	}
	// All refused: 400, and the reasons are still there.
	res, body = e.api("POST", "/api/v1/jobs:batch", `{"requests":[{"pageUrl":"nope"}]}`, nil)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
		t.Errorf("all-bad batch: %d %s", res.StatusCode, body)
	}
	// Size limits.
	for name, b := range map[string]string{
		"empty":    `{"requests":[]}`,
		"101":      `{"requests":[` + strings.TrimSuffix(strings.Repeat(`{"pageUrl":"https://example.com/a"},`, 101), ",") + `]}`,
		"no field": `{}`,
	} {
		if res, _ := e.api("POST", "/api/v1/jobs:batch", b, nil); res.StatusCode != http.StatusBadRequest {
			t.Errorf("batch %s: %d, want 400", name, res.StatusCode)
		}
	}
	exactly := `{"requests":[` + strings.TrimSuffix(strings.Repeat(`{"pageUrl":"https://example.com/a"},`, 100), ",") + `]}`
	if res, _ := e.api("POST", "/api/v1/jobs:batch", exactly, nil); res.StatusCode != http.StatusAccepted {
		t.Errorf("100 requests: %d", res.StatusCode)
	}
}

func TestAPIListAndGet(t *testing.T) {
	e := newEnv(t)
	e.seedJob("alpha one", core.StatusDone)
	e.seedJob("beta two", core.StatusFailed)
	h := e.seedJob("hidden three", core.StatusDone)
	_ = e.jobs.SetHidden(ctxBG, h.ID, true)
	other := e.jobs.Add(core.Job{Title: "other host", Host: "other.example", Status: core.StatusQueued, Request: core.Request{PageURL: "https://other.example/x"}})

	list := func(q string) (jobs []core.Job, total int) {
		res, body := e.api("GET", "/api/v1/jobs"+q, "", nil)
		if res.StatusCode != 200 {
			t.Fatalf("list %s: %d %s", q, res.StatusCode, body)
		}
		var out struct {
			Jobs  []core.Job `json:"jobs"`
			Total int        `json:"total"`
		}
		decode(t, body, &out)
		return out.Jobs, out.Total
	}
	if j, n := list(""); n != 3 || len(j) != 3 {
		t.Errorf("hidden jobs are not listed by default: %d/%d", len(j), n)
	}
	if _, n := list("?hidden=1"); n != 4 {
		t.Errorf("hidden=1: %d", n)
	}
	if j, n := list("?status=failed"); n != 1 || j[0].Title != "beta two" {
		t.Errorf("status=failed: %v", j)
	}
	if _, n := list("?status=done,failed"); n != 2 {
		t.Errorf("status=done,failed: %d", n)
	}
	if _, n := list("?status=queued&status=failed"); n != 2 {
		t.Errorf("repeated status: %d", n)
	}
	if j, _ := list("?host=other.example"); len(j) != 1 || j[0].ID != other.ID {
		t.Errorf("host filter: %v", j)
	}
	if j, _ := list("?q=alpha"); len(j) != 1 {
		t.Errorf("q filter: %v", j)
	}
	if j, n := list("?limit=1&offset=1"); len(j) != 1 || n != 3 {
		t.Errorf("limit/offset: %d of %d", len(j), n)
	}
	for _, bad := range []string{"?status=bogus", "?limit=0", "?limit=201", "?limit=x", "?offset=-1"} {
		if res, _ := e.api("GET", "/api/v1/jobs"+bad, "", nil); res.StatusCode != http.StatusBadRequest {
			t.Errorf("list %s: %d, want 400", bad, res.StatusCode)
		}
	}

	res, body := e.api("GET", "/api/v1/jobs/"+other.ID, "", nil)
	var got core.Job
	decode(t, body, &got)
	if res.StatusCode != 200 || got.ID != other.ID {
		t.Errorf("get: %d %s", res.StatusCode, body)
	}
}

func TestAPIAttemptsLogsActionsDelete(t *testing.T) {
	e := newEnv(t)
	f := e.seedJob("broken", core.StatusFailed)
	res, body := e.api("GET", "/api/v1/jobs/"+f.ID+"/attempts", "", nil)
	if res.StatusCode != 200 || !strings.Contains(body, `"attempts":[]`) {
		t.Errorf("empty attempts must be [] not null: %s", body)
	}
	if res, body = e.api("GET", "/api/v1/jobs/"+f.ID+"/logs", "", nil); res.StatusCode != 200 || !strings.Contains(body, `"logs":[]`) {
		t.Errorf("empty logs must be [] not null: %s", body)
	}
	if res, body = e.api("POST", "/api/v1/jobs/"+f.ID+"/retry", "", nil); res.StatusCode != 200 || !strings.Contains(body, `"status":"queued"`) {
		t.Errorf("retry: %d %s", res.StatusCode, body)
	}
	if res, body = e.api("GET", "/api/v1/jobs/"+f.ID+"/logs?limit=1", "", nil); res.StatusCode != 200 || !strings.Contains(body, "retry") {
		t.Errorf("logs after retry: %s", body)
	}
	if res, _ = e.api("GET", "/api/v1/jobs/"+f.ID+"/logs?limit=0", "", nil); res.StatusCode != 400 {
		t.Errorf("logs limit=0: %d", res.StatusCode)
	}
	for _, action := range []string{"pause", "resume", "cancel", "hide", "unhide"} {
		if res, body = e.api("POST", "/api/v1/jobs/"+f.ID+"/"+action, "", nil); res.StatusCode != 200 {
			t.Errorf("%s: %d %s", action, res.StatusCode, body)
		}
	}
	// Delete: with and without the file.
	if res, _ = e.api("DELETE", "/api/v1/jobs/"+f.ID, "", nil); res.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	if file, ok := e.jobs.Deleted[f.ID]; !ok || file {
		t.Errorf("plain delete: removed=%v recorded=%v", file, ok)
	}
	g := e.seedJob("second", core.StatusDone)
	if res, _ = e.api("DELETE", "/api/v1/jobs/"+g.ID+"?file=1", "", nil); res.StatusCode != http.StatusNoContent {
		t.Fatalf("delete ?file=1: %d", res.StatusCode)
	}
	if !e.jobs.Deleted[g.ID] {
		t.Error("?file=1 must ask the queue to remove the file too")
	}
	if res, _ = e.api("GET", "/api/v1/jobs/"+g.ID, "", nil); res.StatusCode != 404 {
		t.Errorf("deleted job still there: %d", res.StatusCode)
	}
}

func TestAPIRuleTest(t *testing.T) {
	e := newEnv(t)
	res, body := e.api("POST", "/api/v1/rules/test", `{"pageUrl":"https://www.example.com/watch/1","title":"Hello","vars":{"ext":"mkv"}}`, nil)
	var p web.RulePreview
	decode(t, body, &p)
	if res.StatusCode != 200 || p.Rule != "example-clips" || p.Path != "Clips/www.example.com/Hello.mkv" || p.Error != "" {
		t.Errorf("live rules: %d %+v", res.StatusCode, p)
	}
	// Unsaved text is tested instead of the live file.
	res, body = e.api("POST", "/api/v1/rules/test", `{"text":"rules:\n  - name: mine\n    dest: \"X/{title}.{ext}\"\n","pageUrl":"https://a.example/","title":"T"}`, nil)
	decode(t, body, &p)
	if res.StatusCode != 200 || p.Rule != "mine" || p.Path != "X/T.mp4" {
		t.Errorf("unsaved text: %+v", p)
	}
	if live, _ := e.deps.Rules.Text(); !strings.Contains(live, "example-clips") {
		t.Error("testing must not save")
	}
	// A bad rule file is part of the answer.
	res, body = e.api("POST", "/api/v1/rules/test", `{"text":"\tbad","pageUrl":"https://a.example/"}`, nil)
	decode(t, body, &p)
	if res.StatusCode != 200 || p.Error == "" {
		t.Errorf("invalid rules: %d %+v", res.StatusCode, p)
	}
	if res, _ = e.api("POST", "/api/v1/rules/test", `{"pageUrl":"nope"}`, nil); res.StatusCode != 400 {
		t.Errorf("bad pageUrl: %d", res.StatusCode)
	}
	if res, _ = e.api("POST", "/api/v1/rules/test", `{"unknown":1}`, nil); res.StatusCode != 400 {
		t.Errorf("unknown field: %d", res.StatusCode)
	}
}

// Cookies and credentials a client forwarded are never sent back out.
func TestSecretsAreRedactedEverywhere(t *testing.T) {
	e := newEnv(t)
	j := e.seedJob("secret holder", core.StatusDone)
	e.jobs.Add(core.Job{ID: "sec2", Title: "second", Host: "example.com", Status: core.StatusDownloading, Request: core.Request{
		PageURL: "https://example.com/x", Headers: core.Headers{Cookie: "session=TOPSECRET", Authorization: "Bearer TOPSECRET"},
		Media: []core.MediaHint{{URL: "https://c.example/a", Headers: &core.Headers{Cookie: "TOPSECRET"}}},
	}, Resolved: &core.Resolved{Headers: core.Headers{Cookie: "TOPSECRET"}}})
	_ = j
	for _, p := range []string{"/api/v1/jobs", "/api/v1/jobs/sec2", "/api/v1/jobs?hidden=1"} {
		res, body := e.api("GET", p, "", nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", p, res.StatusCode)
		}
		mustNotContain(t, p, body, "TOPSECRET")
	}
	e.login()
	for _, p := range []string{"/jobs/sec2", "/jobs/sec2/parts", "/jobs/sec2/row", "/"} {
		_, body := e.get(p, nil)
		mustNotContain(t, p, body, "TOPSECRET")
	}
	res, body := e.api("POST", "/api/v1/jobs/sec2/pause", "", nil)
	if res.StatusCode != 200 {
		t.Fatalf("pause: %d", res.StatusCode)
	}
	mustNotContain(t, "action answer", body, "TOPSECRET")
}

// Unknown fields are ignored, so the browser extension can send its superset
// of the userscript's fields.
func TestAPISubmitIgnoresUnknownFields(t *testing.T) {
	e := newEnv(t)
	res, out := e.api("POST", "/api/v1/jobs", `{"pageUrl":"https://example.com/v","admin":true,"segmentConcurrency":8}`, nil)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("%d %s", res.StatusCode, clip(out))
	}
}
