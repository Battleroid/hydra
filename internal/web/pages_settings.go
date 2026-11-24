package web

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// ---- rules ----

type rulesData struct {
	Text                                            string
	Error                                           string // from a failed save
	ErrLine                                         int    // the line Error points at, if it names one
	SampleURL, SampleTitle, SampleExt, SampleHeight string
	MatchKeys, RuleKeys, FileKeys, Vars, Funcs      []RuleRef
	Snippets                                        []RuleSnippet
}

func (s *Server) rulesPage(w http.ResponseWriter, r *http.Request) {
	text, err := s.d.Rules.Text()
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	s.renderRules(w, r, http.StatusOK, rulesData{Text: text})
}

func (s *Server) renderRules(w http.ResponseWriter, r *http.Request, status int, d rulesData) {
	if d.SampleURL == "" {
		d.SampleURL, d.SampleTitle, d.SampleExt, d.SampleHeight = "https://example.com/watch/42", "Sample clip", "mp4", "720"
	}
	d.ErrLine = errorLine(d.Error)
	d.MatchKeys, d.RuleKeys, d.FileKeys, d.Vars, d.Funcs, d.Snippets = RuleMatchKeys(), RuleKeys(), RuleFileKeys(), RuleVars(), RuleFuncs(), RuleSnippets()
	s.rd.Page(w, r, status, "rules/index", Page{Title: "Rules", Scripts: []string{"js/rules.js"}, Data: d})
}

func (s *Server) rulesSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	text := strings.ReplaceAll(r.PostFormValue("text"), "\r\n", "\n")
	if len(text) > maxRulesText {
		s.renderRules(w, r, http.StatusBadRequest, rulesData{Text: text, Error: "The rule file is larger than 256 KB."})
		return
	}
	if err := s.d.Rules.Save(text); err != nil {
		if errors.Is(err, core.ErrInvalid) {
			d := rulesData{Text: text, Error: cleanMessage(err), SampleURL: r.PostFormValue("url"), SampleTitle: r.PostFormValue("title"), SampleExt: r.PostFormValue("ext"), SampleHeight: r.PostFormValue("height")}
			s.renderRules(w, r, http.StatusBadRequest, d)
			return
		}
		s.pageErr(w, r, err)
		return
	}
	s.flashTo(w, r, "/rules", "ok", "Rules saved", "New downloads use them straight away.")
}

type previewData struct {
	Empty   bool
	Preview RulePreview
	Keys    []kv
	ErrLine int        // the line a rule-file error points at, 0 if none
	Steps   []ruleStep // the rules as the walk met them, up to the one that matched
	Winner  *ruleStep  // the step that matched, nil when there is none to explain
	Default bool       // the default rule took it: nothing else matched
}

type kv struct{ K, V string }

// rulesPreview is the live test panel: it runs the editor's unsaved text
// through Rules.Test and renders the outcome as a fragment. A rule error is
// part of the answer (status 200), not a failed request, so htmx swaps it.
func (s *Server) rulesPreview(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	text := strings.ReplaceAll(r.PostFormValue("text"), "\r\n", "\n")
	page := strings.TrimSpace(r.PostFormValue("url"))
	d := previewData{}
	switch {
	case strings.TrimSpace(text) == "":
		d.Empty = true
	case len(text) > maxRulesText:
		d.Preview = RulePreview{Error: "The rule file is larger than 256 KB."}
	case !isHTTPURL(page):
		d.Preview = RulePreview{Error: "Enter an absolute http or https URL to test."}
	default:
		vars := map[string]string{}
		if v := strings.TrimSpace(r.PostFormValue("ext")); v != "" {
			vars["ext"] = strings.TrimPrefix(v, ".")
		}
		if v := strings.TrimSpace(r.PostFormValue("height")); v != "" {
			if _, err := strconv.Atoi(v); err == nil {
				vars["height"] = v
			}
		}
		d.Preview = s.d.Rules.Test(text, page, strings.TrimSpace(r.PostFormValue("title")), vars)
		for _, k := range sortedKeys(d.Preview.Captures) {
			d.Keys = append(d.Keys, kv{k, d.Preview.Captures[k]})
		}
		d.explain(text, page, strings.TrimSpace(r.PostFormValue("title")))
	}
	s.rd.Fragment(w, r, http.StatusOK, "rules/index", "rules.preview", Page{Data: d})
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ---- settings ----

type settingsData struct {
	Tokens        []Token
	Info          SystemInfo
	UserscriptURL string
	NewToken      string // plaintext, shown once
	NewName       string
	Error         string
	Open          bool
	Runtime       runtimeData
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, http.StatusOK, settingsData{})
}

func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, status int, d settingsData) {
	toks, err := s.d.Tokens.List(r.Context())
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	d.Tokens = toks
	d.Info = s.d.System.Info(r.Context())
	if d.Runtime.Sections == nil {
		d.Runtime = s.runtimeSettings(r, nil, nil, r.URL.Query().Get("saved"))
	}
	d.Open = s.auth.open
	d.UserscriptURL = s.userscriptURL(r)
	s.rd.Page(w, r, status, "settings/index", Page{Title: "Settings", Data: d})
}

// userscriptURL is the address people install the userscript from.
func (s *Server) userscriptURL(r *http.Request) string {
	base := ""
	if s.publicURL != nil {
		base = strings.TrimRight(s.publicURL.String(), "/")
	}
	return base + "/userscript/hydra.user.js"
}

func (s *Server) tokenCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len(name) > 80 {
		s.renderSettings(w, r, http.StatusBadRequest, settingsData{NewName: name, Error: "Give the token a name of up to 80 characters, such as the device it is for."})
		return
	}
	plain, _, err := s.d.Tokens.Create(r.Context(), name)
	if err != nil {
		if errors.Is(err, core.ErrInvalid) {
			s.renderSettings(w, r, http.StatusBadRequest, settingsData{NewName: name, Error: cleanMessage(err)})
			return
		}
		s.pageErr(w, r, err)
		return
	}
	// The plaintext is rendered into this one response and kept nowhere.
	w.Header().Set("Cache-Control", "no-store")
	s.renderSettings(w, r, http.StatusOK, settingsData{NewToken: plain, NewName: name})
}

func (s *Server) tokenRevoke(w http.ResponseWriter, r *http.Request) {
	if err := s.d.Tokens.Revoke(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			s.flashTo(w, r, "/settings", "warn", "That token is already gone", "")
			return
		}
		s.pageErr(w, r, err)
		return
	}
	s.flashTo(w, r, "/settings", "ok", "Token revoked", "Anything using it can no longer connect.")
}

// explain adds the walk through the rules to a preview, and the line an
// error points at. The walk is dropped unless it ends on the rule the router
// chose, so it cannot disagree with the result.
func (d *previewData) explain(text, page, title string) {
	d.ErrLine = errorLine(d.Preview.Error)
	if d.Preview.Rule == "" {
		return
	}
	steps := explainRules(text, page, title)
	if len(steps) == 0 || !steps[len(steps)-1].Hit || steps[len(steps)-1].Name != d.Preview.Rule {
		return
	}
	d.Steps = steps[:len(steps)-1]
	d.Winner = &steps[len(steps)-1]
	d.Default = d.Winner.Default
}
