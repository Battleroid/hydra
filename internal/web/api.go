package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/Battleroid/hydra/internal/core"
)

// Limits on what the API accepts.
const (
	maxJobBody    = 64 << 10 // one request
	maxBatchBody  = 2 << 20  // up to maxBatch requests
	maxBatch      = 100
	maxMediaHints = 20
	maxURLLen     = 8192
	defaultLimit  = 50
	maxLimit      = 200
)

// errBody is the shape of every API error.
func errBody(msg string) map[string]string { return map[string]string{"error": msg} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"encoding failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// notFoundMsg is the message for anything that is not there.
const notFoundMsg = "Not found."

// statusFor maps service errors to HTTP statuses. Anything unrecognised is a
// 500 with a generic message: the detail goes to the log, not the client.
func statusFor(err error) (int, string) {
	switch {
	case errors.Is(err, core.ErrNotFound):
		return http.StatusNotFound, notFoundMsg
	case errors.Is(err, core.ErrInvalid):
		return http.StatusBadRequest, cleanMessage(err)
	}
	return http.StatusInternalServerError, "Something went wrong on the server."
}

// cleanMessage is an ErrInvalid's text without the sentinel's own prefix.
func cleanMessage(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, core.ErrInvalid.Error()+": ")
	msg = strings.TrimSuffix(msg, ": "+core.ErrInvalid.Error())
	if msg == "" {
		return core.ErrInvalid.Error()
	}
	return msg
}

// apiErr writes err as an API error, logging unexpected failures.
func (s *Server) apiErr(w http.ResponseWriter, r *http.Request, err error) {
	code, msg := statusFor(err)
	if code == http.StatusInternalServerError {
		s.log.Error("api error", "method", r.Method, "route", r.Pattern, "err", err)
	}
	writeJSON(w, code, errBody(msg))
}

// decodeBody reads one JSON document of at most the route's limit, rejecting
// trailing data. Unknown fields are ignored so newer clients (and the
// browser extension's superset of fields) keep working against this server.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return fmt.Errorf("%w: request body is larger than %d KB", core.ErrInvalid, mbe.Limit>>10)
		}
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: empty body", core.ErrInvalid)
		}
		return fmt.Errorf("%w: malformed JSON: %v", core.ErrInvalid, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: unexpected data after the JSON document", core.ErrInvalid)
	}
	return nil
}

// ---- validation ----

func isHTTPURL(raw string) bool {
	if raw == "" || len(raw) > maxURLLen {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs() && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// validateRequest checks a submitted request and returns the cleaned copy:
// media hints that are not http(s) URLs (blob: URLs from a <video> element,
// for one) are dropped, since they could never be fetched anyway.
func validateRequest(req core.Request) (core.Request, error) {
	bad := func(format string, a ...any) (core.Request, error) {
		return req, fmt.Errorf("%w: %s", core.ErrInvalid, fmt.Sprintf(format, a...))
	}
	if !isHTTPURL(req.PageURL) {
		return bad("pageUrl must be an absolute http or https URL")
	}
	if len(req.Media) > maxMediaHints {
		return bad("at most %d media hints are accepted", maxMediaHints)
	}
	if len(req.Title) > 1000 {
		return bad("title is longer than 1000 characters")
	}
	hints := make([]core.MediaHint, 0, len(req.Media))
	for _, m := range req.Media {
		if !isHTTPURL(m.URL) {
			continue
		}
		switch m.Kind {
		case "", core.KindHLS, core.KindDASH, core.KindDirect:
		default:
			return bad("media kind %q is not one of hls, dash, direct", m.Kind)
		}
		hints = append(hints, m)
	}
	req.Media = hints
	if req.Quality.MaxHeight < 0 || req.Quality.MaxHeight > 8640 {
		return bad("quality.maxHeight must be between 0 and 8640")
	}
	switch req.Overwrite {
	case "", core.OverwriteRename, core.OverwriteReplace, core.OverwriteSkip:
	default:
		return bad("overwrite must be rename, overwrite or skip")
	}
	if strings.ContainsAny(req.Filename, "/\\\x00") {
		return bad("filename is a name without directories")
	}
	if req.Dest != "" {
		if strings.HasPrefix(req.Dest, "/") || strings.ContainsAny(req.Dest, "\\\x00") {
			return bad("dest must be a relative path")
		}
		for _, seg := range strings.Split(req.Dest, "/") {
			if seg == ".." {
				return bad("dest must stay inside the library")
			}
		}
	}
	if len(req.Vars) > 32 {
		return bad("at most 32 vars are accepted")
	}
	return req, nil
}

// accepted is the response to a submitted job.
type accepted struct {
	ID       string      `json:"id"`
	Status   core.Status `json:"status"`
	Rule     string      `json:"rule,omitempty"`
	DestPath string      `json:"destPath,omitempty"`
}

func acceptedFrom(j *core.Job) accepted {
	return accepted{ID: j.ID, Status: j.Status, Rule: j.Rule, DestPath: j.DestPath}
}

// ---- handlers ----

func (s *Server) apiSubmit(w http.ResponseWriter, r *http.Request) {
	var req core.Request
	if err := decodeBody(w, r, &req); err != nil {
		s.apiErr(w, r, err)
		return
	}
	req, err := validateRequest(req)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	j, err := s.d.Jobs.Submit(r.Context(), req)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, acceptedFrom(j))
}

// batchResult is one entry of a batch answer, in request order.
type batchResult struct {
	*accepted
	Error string `json:"error,omitempty"`
}

func (s *Server) apiSubmitBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Requests []core.Request `json:"requests"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		s.apiErr(w, r, err)
		return
	}
	if len(body.Requests) == 0 || len(body.Requests) > maxBatch {
		s.apiErr(w, r, fmt.Errorf("%w: send between 1 and %d requests", core.ErrInvalid, maxBatch))
		return
	}
	results := make([]batchResult, len(body.Requests))
	ok := 0
	for i, req := range body.Requests {
		cleaned, err := validateRequest(req)
		var j *core.Job
		if err == nil {
			j, err = s.d.Jobs.Submit(r.Context(), cleaned)
		}
		if err != nil {
			code, msg := statusFor(err)
			if code == http.StatusInternalServerError {
				s.log.Error("batch submit", "index", i, "err", err)
			}
			results[i] = batchResult{Error: msg}
			continue
		}
		a := acceptedFrom(j)
		results[i] = batchResult{accepted: &a}
		ok++
	}
	status := http.StatusAccepted
	if ok == 0 {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]any{"results": results})
}

func parseStatuses(raw []string) ([]core.Status, error) {
	var out []core.Status
	for _, v := range raw {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			ss, ok := expandStatus(p)
			if !ok {
				return nil, fmt.Errorf("%w: unknown status %q", core.ErrInvalid, p)
			}
			out = append(out, ss...)
		}
	}
	return out, nil
}

// allStatuses is every job status, in the order the UI lists them.
var allStatuses = []core.Status{
	core.StatusQueued, core.StatusResolving, core.StatusDownloading, core.StatusMuxing,
	core.StatusPaused, core.StatusDone, core.StatusFailed, core.StatusCanceled, core.StatusSkipped,
}

// expandStatus turns a status word into statuses; "active" covers the three
// that hold a worker.
func expandStatus(word string) ([]core.Status, bool) {
	word = strings.ToLower(word)
	if word == "active" {
		return []core.Status{core.StatusResolving, core.StatusDownloading, core.StatusMuxing}, true
	}
	for _, st := range allStatuses {
		if string(st) == word {
			return []core.Status{st}, true
		}
	}
	return nil, false
}

func intParam(r *http.Request, name string, def, lo, hi int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%w: %s must be a number between %d and %d", core.ErrInvalid, name, lo, hi)
	}
	return n, nil
}

func (s *Server) apiList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	statuses, err := parseStatuses(q["status"])
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	limit, err := intParam(r, "limit", defaultLimit, 1, maxLimit)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	offset, err := intParam(r, "offset", 0, 0, 1<<30)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	// q is the queue page's query box (status:failed -host:x.com size:>1g words);
	// status and host stay as extra filters. Bad parts of q are reported in "notes".
	qs := q.Get("q")
	if len(qs) > 500 {
		qs = qs[:500]
	}
	f, notes := parseQuery(qs, q.Get("hidden") == "1", 1)
	f.Host, f.Limit, f.Offset = q.Get("host"), limit, offset
	f.Sort, f.Desc = parseSort(q.Get("sort"), q.Get("dir"))
	if len(statuses) > 0 {
		if len(f.Status) == 0 {
			f.Status = statuses
		} else {
			var both []core.Status
			for _, st := range statuses {
				if slices.Contains(f.Status, st) {
					both = append(both, st)
				}
			}
			f.Status = append(both, noStatus) // noStatus matches nothing: it keeps an empty overlap empty
		}
	}
	jobs, total, err := s.d.Jobs.List(r.Context(), f)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	out := make([]core.Job, len(jobs))
	for i := range jobs {
		out[i] = redactJob(jobs[i])
	}
	body := map[string]any{"jobs": out, "total": total}
	if len(notes) > 0 {
		body["notes"] = notes
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) apiGet(w http.ResponseWriter, r *http.Request) {
	j, err := s.d.Jobs.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, redactJob(*j))
}

func (s *Server) apiAttempts(w http.ResponseWriter, r *http.Request) {
	at, err := s.d.Jobs.Attempts(r.Context(), r.PathValue("id"))
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	if at == nil {
		at = []core.Attempt{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempts": at})
}

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	limit, err := intParam(r, "limit", 500, 1, 5000)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	lines, err := s.d.Jobs.Logs(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	if lines == nil {
		lines = []core.LogLine{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": lines})
}

// jobAction runs one of the state-changing job verbs.
func (s *Server) jobAction(r *http.Request, id, action string) error {
	ctx := r.Context()
	switch action {
	case "retry":
		return s.d.Jobs.Retry(ctx, id)
	case "pause":
		return s.d.Jobs.Pause(ctx, id)
	case "resume":
		return s.d.Jobs.Resume(ctx, id)
	case "cancel":
		return s.d.Jobs.Cancel(ctx, id)
	case "hide":
		return s.d.Jobs.SetHidden(ctx, id, true)
	case "unhide":
		return s.d.Jobs.SetHidden(ctx, id, false)
	case "delete":
		return s.d.Jobs.Delete(ctx, id, false)
	case "delete-file":
		return s.d.Jobs.Delete(ctx, id, true)
	}
	return fmt.Errorf("%w: unknown action %q", core.ErrInvalid, action)
}

func (s *Server) apiAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	switch action {
	case "retry", "pause", "resume", "cancel", "hide", "unhide":
	default:
		s.apiErr(w, r, fmt.Errorf("%w: unknown action %q", core.ErrNotFound, action))
		return
	}
	if err := s.jobAction(r, id, action); err != nil {
		s.apiErr(w, r, err)
		return
	}
	j, err := s.d.Jobs.Get(r.Context(), id)
	if err != nil {
		s.apiErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, redactJob(*j))
}

func (s *Server) apiDelete(w http.ResponseWriter, r *http.Request) {
	removeFile := r.URL.Query().Get("file") == "1"
	if err := s.d.Jobs.Delete(r.Context(), r.PathValue("id"), removeFile); err != nil {
		s.apiErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ruleTestBody is the body of POST /api/v1/rules/test.
type ruleTestBody struct {
	Text    string            `json:"text"`
	PageURL string            `json:"pageUrl"`
	Title   string            `json:"title"`
	Vars    map[string]string `json:"vars"`
}

func (s *Server) apiRuleTest(w http.ResponseWriter, r *http.Request) {
	var b ruleTestBody
	if err := decodeBody(w, r, &b); err != nil {
		s.apiErr(w, r, err)
		return
	}
	if !isHTTPURL(b.PageURL) {
		s.apiErr(w, r, fmt.Errorf("%w: pageUrl must be an absolute http or https URL", core.ErrInvalid))
		return
	}
	if len(b.Text) > maxRulesText {
		s.apiErr(w, r, fmt.Errorf("%w: rules text is larger than %d KB", core.ErrInvalid, maxRulesText>>10))
		return
	}
	writeJSON(w, http.StatusOK, s.d.Rules.Test(b.Text, b.PageURL, b.Title, b.Vars))
}

// maxRulesText bounds a rule file submitted for saving or testing.
const maxRulesText = 256 << 10

// ---- redaction ----

const redacted = "[redacted]"

// redactHeaders hides the secrets in request headers: cookies and
// authorization are what a client forwards so the download works, and
// nothing that reads a job back needs them.
func redactHeaders(h core.Headers) core.Headers {
	if h.Cookie != "" {
		h.Cookie = redacted
	}
	if h.Authorization != "" {
		h.Authorization = redacted
	}
	return h
}

// redactJob returns a copy of j that is safe to send to a browser or an API
// client: forwarded cookies and credentials are replaced by a marker. Slices
// and pointers inside are copied, never edited in place.
func redactJob(j core.Job) core.Job {
	j.Request.Headers = redactHeaders(j.Request.Headers)
	if len(j.Request.Media) > 0 {
		media := make([]core.MediaHint, len(j.Request.Media))
		copy(media, j.Request.Media)
		for i := range media {
			if media[i].Headers != nil {
				h := redactHeaders(*media[i].Headers)
				media[i].Headers = &h
			}
		}
		j.Request.Media = media
	}
	if j.Resolved != nil {
		r := *j.Resolved
		r.Headers = redactHeaders(r.Headers)
		j.Resolved = &r
	}
	return j
}

func redactEvent(ev core.Event) core.Event {
	if ev.Job != nil {
		j := redactJob(*ev.Job)
		ev.Job = &j
	}
	return ev
}

// ---- library path helpers shared with the pages ----

// cleanRel normalises a library path from a query or form field: slash
// separated, no leading slash. It does not decide whether the path is safe:
// the Library does, and its error is passed through.
func cleanRel(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return p
}

func parentRel(p string) string {
	d := path.Dir(p)
	if d == "." || d == "/" {
		return ""
	}
	return d
}
