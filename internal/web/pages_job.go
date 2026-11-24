package web

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const logTail = 500

type candView struct {
	core.Candidate
	Picked bool // this is the URL extraction went with
	Shown  string
}

type attemptView struct {
	core.Attempt
	Day    string // set on the first attempt of a day
	Took   string
	Status string // ok | down | info (still running)
}

type logView struct {
	At    string // RFC 3339, so the page knows how far the log has been read
	Time  string
	Level string
	Msg   string
}

type playerView struct {
	URL      string // /library/raw/<path>
	Download string
	Name     string
	Audio    bool
	Duration string
}

type jobDetail struct {
	Row        jobRow
	Job        core.Job
	Res        *core.Resolved
	Resolution string
	MediaURL   string
	Candidates []candView
	Accepted   int
	Attempts   []attemptView
	Logs       []logView
	FileGone   bool
	HasPlayer  bool
}

func resolutionText(r *core.Resolved) string {
	switch {
	case r == nil:
		return ""
	case r.Width > 0 && r.Height > 0:
		s := fmt.Sprintf("%d×%d", r.Width, r.Height)
		if r.FPS > 0 {
			s += fmt.Sprintf(" @ %.0f fps", r.FPS)
		}
		return s
	case r.Height > 0:
		return fmt.Sprintf("%dp", r.Height)
	}
	return ""
}

// playable maps a file extension to a player kind: "video", "audio" or "".
func playable(name string) string {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")) {
	case "mp4", "m4v", "webm", "mov", "mkv":
		return "video"
	case "mp3", "m4a", "aac", "ogg", "opus", "flac", "wav":
		return "audio"
	}
	return ""
}

func (s *Server) jobDetail(r *http.Request, id string) (*jobDetail, error) {
	ctx := r.Context()
	j, err := s.d.Jobs.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	rj := redactJob(*j)
	d := &jobDetail{Row: newJobRow(rj, true), Job: rj, Res: rj.Resolved}
	if d.Res != nil {
		d.Resolution = resolutionText(d.Res)
		d.MediaURL = d.Res.URL
		for _, c := range d.Res.Candidates {
			cv := candView{Candidate: c, Picked: c.Accepted && (c.URL == d.Res.URL || (c.FinalURL != "" && c.FinalURL == d.Res.URL))}
			if c.Accepted {
				d.Accepted++
			}
			d.Candidates = append(d.Candidates, cv)
		}
	}
	at, err := s.d.Jobs.Attempts(ctx, id)
	if err != nil {
		return nil, err
	}
	lastDay := ""
	for i := len(at) - 1; i >= 0; i-- { // newest first
		a := at[i]
		v := attemptView{Attempt: a, Status: "info"}
		if a.EndedAt != nil {
			v.Took = a.EndedAt.Sub(a.StartedAt).Round(100 * time.Millisecond).String()
			v.Status = "ok"
		}
		if a.Error != "" {
			v.Status = "down"
		}
		if day := a.StartedAt.UTC().Format("2006-01-02"); day != lastDay {
			v.Day, lastDay = day, day
		}
		d.Attempts = append(d.Attempts, v)
	}
	return d, nil
}

func (s *Server) logsFor(r *http.Request, id string) []logView {
	lines, err := s.d.Jobs.Logs(r.Context(), id, logTail)
	if err != nil {
		s.log.Warn("job logs", "id", id, "err", err)
		return nil
	}
	out := make([]logView, len(lines))
	for i, l := range lines {
		out[i] = logView{At: l.At.UTC().Format(time.RFC3339Nano), Time: l.At.UTC().Format("15:04:05"), Level: logLevel(l.Level), Msg: l.Msg}
	}
	return out
}

func logLevel(l string) string {
	switch l {
	case "debug", "info", "warn", "error":
		return l
	}
	return "info"
}

// playerFor describes the inline player for a finished job, or nil. The
// library is asked whether the file is still there, so a job whose file was
// deleted shows a notice instead of a player that cannot play.
func (s *Server) playerFor(r *http.Request, d *jobDetail) (*playerView, bool) {
	if !d.Row.HasFile {
		return nil, false
	}
	kind := playable(d.Row.DestPath)
	if _, err := s.d.Library.Stat(cleanRel(d.Row.DestPath)); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, true
		}
		return nil, false
	}
	raw := "/library/raw/" + pathEscape(cleanRel(d.Row.DestPath))
	if kind == "" {
		return nil, false
	}
	p := &playerView{URL: raw, Download: raw + "?dl=1", Name: path.Base(d.Row.DestPath), Audio: kind == "audio"}
	if d.Res != nil {
		p.Duration = HumanDuration(d.Res.Duration)
		if p.Duration == "—" {
			p.Duration = ""
		}
	}
	return p, false
}

type jobPage struct {
	*jobDetail
	Player *playerView
	Logs   []logView
	Gone   bool
}

func (s *Server) jobPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.jobDetail(r, id)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	p := jobPage{jobDetail: d, Logs: s.logsFor(r, id)}
	p.Player, p.Gone = s.playerFor(r, d)
	title := d.Row.Title
	s.rd.Page(w, r, http.StatusOK, "jobs/detail", Page{Title: truncMid(title, 60), Scripts: []string{"js/job.js"}, Data: p})
}

func (s *Server) renderParts(w http.ResponseWriter, r *http.Request, id string) {
	d, err := s.jobDetail(r, id)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	p := jobPage{jobDetail: d}
	s.rd.Fragment(w, r, http.StatusOK, "jobs/detail", "job.parts", Page{Data: p})
}

func (s *Server) jobPartsFragment(w http.ResponseWriter, r *http.Request) {
	s.renderParts(w, r, r.PathValue("id"))
}

func (s *Server) jobInfoFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.jobDetail(r, r.PathValue("id"))
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	s.rd.Fragment(w, r, http.StatusOK, "jobs/detail", "job.info", Page{Data: jobPage{jobDetail: d}})
}

func (s *Server) jobPlayerFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.jobDetail(r, r.PathValue("id"))
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	p := jobPage{jobDetail: d}
	p.Player, p.Gone = s.playerFor(r, d)
	s.rd.Fragment(w, r, http.StatusOK, "jobs/detail", "job.player", Page{Data: p})
}
