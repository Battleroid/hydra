package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Battleroid/hydra/internal/core"
)

const pageSize = 50

// jobRow is a job as the queue table and the detail header show it.
type jobRow struct {
	ID, Title, Host, DestPath, Error, PageURL string
	Status                                    core.Status
	Tone                                      string // badge status
	Active, Terminal, Hidden                  bool
	Progress                                  core.Progress
	Attempts                                  int
	CreatedAt                                 time.Time
	Size                                      int64

	CanRetry, CanPause, CanResume, CanCancel bool
	HasFile                                  bool
	ShowHidden                               bool // the page lists hidden jobs: hiding keeps the row
}

// toneFor is the badge status for a job status.
func toneFor(st core.Status) string {
	switch st {
	case core.StatusDone:
		return "ok"
	case core.StatusFailed:
		return "down"
	case core.StatusPaused:
		return "paused"
	case core.StatusResolving, core.StatusDownloading, core.StatusMuxing:
		return "info"
	case core.StatusSkipped:
		return "maint"
	}
	return "unknown" // queued, canceled
}

func newJobRow(j core.Job, showHidden bool) jobRow {
	row := jobRow{
		ID: j.ID, Title: j.Title, Host: j.Host, DestPath: j.DestPath, Error: j.Error, PageURL: j.Request.PageURL,
		Status: j.Status, Tone: toneFor(j.Status), Active: j.Status.Active(), Terminal: j.Status.Terminal(), Hidden: j.Hidden,
		Progress: j.Progress, Attempts: j.Attempts, CreatedAt: j.CreatedAt, Size: j.Size, ShowHidden: showHidden,
	}
	if row.Title == "" {
		row.Title = j.Request.Title
	}
	if row.Title == "" {
		row.Title = j.Request.PageURL
	}
	switch j.Status {
	case core.StatusFailed, core.StatusCanceled, core.StatusSkipped:
		row.CanRetry = true
	case core.StatusQueued, core.StatusResolving, core.StatusDownloading, core.StatusMuxing:
		row.CanPause = true
	case core.StatusPaused:
		row.CanResume = true
	}
	row.CanCancel = !j.Status.Terminal()
	row.HasFile = j.Status == core.StatusDone && j.DestPath != ""
	return row
}

// Percent is the progress bar's value, kept inside 0-100.
func (r jobRow) Percent() float64 { return min(max(r.Progress.Percent, 0), 100) }

// StatusIcon is the badge's icon where the tone's own would say too little: a
// queued job is not an unknown one. "" keeps the tone's icon.
func (r jobRow) StatusIcon() string {
	switch r.Status {
	case core.StatusQueued:
		return "clock"
	case core.StatusResolving:
		return "search"
	case core.StatusDownloading:
		return "download"
	case core.StatusCanceled:
		return "close"
	}
	return ""
}

// ProgressMeta is the line under the progress bar: only the parts that are
// known, joined by " · ". full adds the bytes and the segments (the job page).
// js/events.js progressMeta writes the same line for live updates.
func (r jobRow) ProgressMeta(full bool) string {
	p := r.Progress
	var parts []string
	add := func(ok bool, s string) {
		if ok {
			parts = append(parts, s)
		}
	}
	add(p.Percent > 0 || p.BytesTotal > 0, fmt.Sprintf("%.0f%%", r.Percent()))
	if full {
		add(p.BytesTotal > 0, HumanBytes(p.BytesDone)+" of "+HumanBytes(p.BytesTotal))
		add(p.BytesTotal <= 0 && p.BytesDone > 0, HumanBytes(p.BytesDone))
		add(p.SegsTotal > 0, fmt.Sprintf("%d/%d segments", p.SegsDone, p.SegsTotal))
	}
	if r.Active {
		add(p.SpeedBps >= 1, HumanRate(p.SpeedBps))
		add(p.ETASeconds > 0, HumanDuration(p.ETASeconds)+" left")
		add(p.ETASeconds <= 0 && p.Stage != "", p.Stage)
		add(len(parts) == 0, "starting")
	}
	return strings.Join(parts, " · ")
}

// StatusWord is what the badge says.
func (r jobRow) StatusWord() string { return string(r.Status) }

// ---- data for the queue page ----

type statsData struct {
	Stats         Stats
	Used, Free    int64
	Total         int64
	UsedPct       float64
	UsageErr      bool
	UsageSeverity string // "", "warn", "down"
}

type queueData struct {
	Rows                         []jobRow
	Total, Page, Pages, From, To int
	Q                            string
	ShowHidden                   bool
	Schema                       map[string]any
	Notes                        []string
	PagerHref                    string
	Stats                        statsData
	Filtered                     bool
	Sort                         string // the sort key in force: always one of sortKeys
	Desc                         bool
	NonDefaultSort               bool // the URL carries sort and dir
	Heads                        map[string]sortHead
	SortMenu                     []sortHead
	SortNow                      sortHead // the column the table is ordered by
}

// sortHead is a sortable column: the header button, and the sort menu's row for it.
type sortHead struct {
	Key, Label string
	Aria       string // aria-sort for the header: ascending, descending or none
	Href       string // where choosing it goes: this column, flipped if it is the current one
	Active     bool
	Desc       bool   // for the active column
	Arrow      string // "↑" or "↓" for the active column
}

// queueHref is the queue's URL for a query, the hidden switch and a sort, with
// no page. sort and dir are left out when they are the default.
func queueHref(q string, hidden bool, key string, desc bool) string {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if hidden {
		v.Set("hidden", "1")
	}
	if key != defaultSort || !desc {
		v.Set("sort", key)
		v.Set("dir", map[bool]string{true: sortDesc, false: sortAsc}[desc])
	}
	if enc := v.Encode(); enc != "" {
		return "/?" + enc
	}
	return "/"
}

func (s *Server) statsData(r *http.Request) statsData {
	var sd statsData
	st, err := s.d.Jobs.Stats(r.Context())
	if err != nil {
		s.log.Warn("stats", "err", err)
	}
	sd.Stats = st
	used, free, err := s.d.Library.Usage()
	if err != nil {
		sd.UsageErr = true
		return sd
	}
	sd.Used, sd.Free, sd.Total = used, free, used+free
	if sd.Total > 0 {
		sd.UsedPct = float64(used) / float64(sd.Total) * 100
	}
	switch {
	case sd.UsedPct >= 95:
		sd.UsageSeverity = "down"
	case sd.UsedPct >= 85:
		sd.UsageSeverity = "warn"
	}
	return sd
}

func (s *Server) statsFragment(w http.ResponseWriter, r *http.Request) {
	s.rd.Fragment(w, r, http.StatusOK, "queue/index", "queue.stats", Page{Data: s.statsData(r)})
}

func pageNum(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		return 1
	}
	return min(n, 1<<20)
}

func (s *Server) queueData(r *http.Request) (queueData, error) {
	q := r.URL.Query()
	d := queueData{Q: strings.TrimSpace(q.Get("q")), ShowHidden: q.Get("hidden") == "1", Page: pageNum(r), Schema: queueSchema()}
	if len(d.Q) > 500 {
		d.Q = d.Q[:500]
	}
	f, notes := parseQuery(d.Q, d.ShowHidden, d.Page)
	d.Notes = notes
	d.Sort, d.Desc = parseSort(q.Get("sort"), q.Get("dir"))
	f.Sort, f.Desc = d.Sort, d.Desc
	d.NonDefaultSort = d.Sort != defaultSort || !d.Desc
	d.Heads = map[string]sortHead{}
	for _, k := range sortKeys {
		h := sortHead{Key: k, Label: sortLabels[k], Aria: "none"}
		nextDesc := defaultDir(k) == sortDesc
		if k == d.Sort {
			h.Active, h.Desc, h.Arrow = true, d.Desc, "↑"
			h.Aria = "ascending"
			if d.Desc {
				h.Aria, h.Arrow = "descending", "↓"
			}
			nextDesc = !d.Desc
			d.SortNow = h
		}
		h.Href = queueHref(d.Q, d.ShowHidden, k, nextDesc)
		if k == d.Sort {
			d.SortNow = h
		}
		d.Heads[k] = h
		d.SortMenu = append(d.SortMenu, h)
	}
	var jobs []core.Job
	total := 0
	if len(f.Status) != 1 || f.Status[0] != noStatus { // else nothing can match: skip the query
		var err error
		if jobs, total, err = s.d.Jobs.List(r.Context(), f); err != nil {
			return d, err
		}
	}
	d.Pages = max((total+pageSize-1)/pageSize, 1)
	if d.Page > d.Pages {
		// The list shrank under a stale page number: show the last page.
		d.Page = d.Pages
		f.Offset = (d.Page - 1) * pageSize
		var err error
		if jobs, total, err = s.d.Jobs.List(r.Context(), f); err != nil {
			return d, err
		}
	}
	d.Total = total
	for _, j := range jobs {
		d.Rows = append(d.Rows, newJobRow(redactJob(j), d.ShowHidden))
	}
	if len(jobs) > 0 {
		d.From = f.Offset + 1
		d.To = f.Offset + len(jobs)
	}
	d.Filtered = d.Q != "" || d.ShowHidden
	d.PagerHref = queueHref(d.Q, d.ShowHidden, d.Sort, d.Desc)
	if strings.Contains(d.PagerHref, "?") {
		d.PagerHref += "&page="
	} else {
		d.PagerHref += "?page="
	}
	return d, nil
}

func (s *Server) queuePage(w http.ResponseWriter, r *http.Request) {
	d, err := s.queueData(r)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Target") == "jobs-results" {
		s.rd.Fragment(w, r, http.StatusOK, "queue/index", "jobs.results", Page{Data: d})
		return
	}
	d.Stats = s.statsData(r)
	s.rd.Page(w, r, http.StatusOK, "queue/index", Page{Title: "Queue", Scripts: []string{"js/queue.js"}, Data: d})
}

// ---- adding jobs from the UI ----

func (s *Server) uiSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.flashTo(w, r, "/", "down", "Could not read the form", "")
		return
	}
	var maxH int
	if v := strings.TrimSpace(r.PostFormValue("maxHeight")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 8640 {
			s.flashTo(w, r, "/", "down", "Max height must be a number such as 720", "")
			return
		}
		maxH = n
	}
	lines := strings.Split(r.PostFormValue("urls"), "\n")
	if len(lines) > maxBatch*2 {
		s.flashTo(w, r, "/", "down", "Too many lines", fmt.Sprintf("Paste at most %d URLs at a time.", maxBatch))
		return
	}
	var ok, bad int
	var firstBad string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if ok+bad >= maxBatch {
			s.flashTo(w, r, "/", "warn", fmt.Sprintf("Added %d, stopped at %d", ok, maxBatch), "Paste the rest in a second batch.")
			return
		}
		req, err := validateRequest(core.Request{PageURL: line, Quality: core.Quality{MaxHeight: maxH}})
		if err == nil {
			_, err = s.d.Jobs.Submit(r.Context(), req)
		}
		if err != nil {
			bad++
			if firstBad == "" {
				firstBad = line
			}
			continue
		}
		ok++
	}
	switch {
	case ok == 0 && bad == 0:
		s.flashTo(w, r, "/", "warn", "Nothing to add", "Paste one page URL per line.")
	case bad == 0:
		s.flashTo(w, r, "/", "ok", fmt.Sprintf("Added %d %s", ok, plural(ok, "download", "downloads")), "")
	default:
		s.flashTo(w, r, "/", "warn", fmt.Sprintf("Added %d, skipped %d", ok, bad), "Not accepted: "+truncMid(firstBad, 80))
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// flashTo redirects to dest with a one-shot message.
func (s *Server) flashTo(w http.ResponseWriter, r *http.Request, dest, status, title, body string) {
	setFlash(w, s.auth, status, title, body)
	redirectTo(w, r, dest)
}

// ---- row actions ----

// uiJobAction is POST /jobs/{id}/{action} from the table's menus and the
// detail header. htmx callers get the new row (or the page parts) back;
// other callers are redirected.
func (s *Server) uiJobAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	hx := r.Header.Get("HX-Request") == "true"
	if err := s.jobAction(r, id, action); err != nil {
		if hx {
			code, msg := statusFor(err)
			if code == http.StatusInternalServerError {
				s.log.Error("job action", "action", action, "err", err)
			}
			// htmx does not swap error responses: tell the page instead.
			w.Header().Set("HX-Trigger", toastTrigger("down", "Could not "+strings.ReplaceAll(action, "-", " ")+" the download", msg))
			w.Header().Set("HX-Reswap", "none")
			w.WriteHeader(http.StatusOK)
			return
		}
		s.pageErr(w, r, err)
		return
	}
	removed := action == "delete" || action == "delete-file"
	switch {
	case hx && r.Header.Get("HX-Target") == "job-parts":
		if removed {
			setFlash(w, s.auth, "ok", "Download removed", "")
			w.Header().Set("HX-Redirect", "/")
			return
		}
		s.renderParts(w, r, id)
	case hx:
		if removed || (action == "hide" && r.URL.Query().Get("hidden") != "1") {
			w.WriteHeader(http.StatusOK) // empty: the row goes away
			return
		}
		s.renderRow(w, r, id, r.URL.Query().Get("hidden") == "1")
	case removed:
		s.flashTo(w, r, "/", "ok", "Download removed", "")
	default:
		redirectTo(w, r, "/jobs/"+url.PathEscape(id))
	}
}

// toastTrigger is an HX-Trigger value that makes the page show a toast.
func toastTrigger(status, title, body string) string {
	b, _ := json.Marshal(map[string]any{"hydra:toast": map[string]string{"status": status, "title": title, "body": body}})
	return string(b)
}

func (s *Server) renderRow(w http.ResponseWriter, r *http.Request, id string, showHidden bool) {
	j, err := s.d.Jobs.Get(r.Context(), id)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	s.rd.Fragment(w, r, http.StatusOK, "queue/index", "jobs.row", Page{Data: newJobRow(redactJob(*j), showHidden)})
}

func (s *Server) jobRowFragment(w http.ResponseWriter, r *http.Request) {
	s.renderRow(w, r, r.PathValue("id"), r.URL.Query().Get("hidden") == "1")
}

// uiBulk is POST /jobs/bulk: one action over several selected rows.
func (s *Server) uiBulk(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody("Could not read the form."))
		return
	}
	action := r.PostFormValue("action")
	switch action {
	case "retry", "pause", "resume", "cancel", "hide", "unhide", "delete", "delete-file":
	default:
		writeJSON(w, http.StatusBadRequest, errBody("Unknown action."))
		return
	}
	ids := r.PostForm["id"]
	if len(ids) == 0 || len(ids) > 200 {
		writeJSON(w, http.StatusBadRequest, errBody("Select between 1 and 200 downloads."))
		return
	}
	type failure struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	failed := []failure{}
	done := 0
	for _, id := range ids {
		if err := s.jobAction(r, id, action); err != nil {
			code, msg := statusFor(err)
			if code == http.StatusInternalServerError {
				s.log.Error("bulk action", "action", action, "id", id, "err", err)
			}
			failed = append(failed, failure{id, msg})
			continue
		}
		done++
	}
	writeJSON(w, http.StatusOK, map[string]any{"done": done, "failed": failed})
}
