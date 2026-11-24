package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Runtime settings: the Downloads and Proxy pool sections of the settings
// page, and GET/PUT /api/v1/settings. Values apply when saved (Settings.Update
// returns once the queue and the pool have them).

// Groups of SettingField.
const (
	settingsDownloads = "downloads"
	settingsPool      = "pool"
)

// settingSection is one form on the settings page.
type settingSection struct {
	ID, Title, Intro string
	Group            string
	Fields           []settingRow
	Saved            bool   // the last save was this section's: "saved, applied"
	Error            string // the last save's failure
}

// settingRow is one field with what the page shows about it.
type settingRow struct {
	SettingField
	Input   string // the value in the input (the submitted one after a failed save)
	Err     string
	Checked bool // bool fields: on
	Unit    string
	Note    string // the field's origin, in words
}

type runtimeData struct {
	Enabled  bool // Deps.Settings is set
	PoolGate bool // the pool exists (HYDRA_POOL is on)
	Sections []settingSection
}

// settingUnits are the input affixes.
var settingUnits = map[string]string{
	"jobs.bandwidthKiB": "KiB/s",
}

func (s *Server) runtimeSettings(r *http.Request, form map[string]string, errs SettingErrors, saved string) runtimeData {
	d := runtimeData{Enabled: s.d.Settings != nil, PoolGate: s.d.Proxies != nil}
	if !d.Enabled {
		return d
	}
	fields := s.d.Settings.Fields(r.Context())
	bad := map[string]string{}
	for _, e := range errs {
		bad[e.Key] = e.Msg
	}
	sections := []settingSection{
		{ID: "downloads", Title: "Downloads", Group: settingsDownloads,
			Intro: "How much runs at once. A change applies as soon as it is saved: a higher limit starts waiting downloads straight away; a lower one stops none, it holds new ones back until enough finish. Segments per job applies to downloads that start after the change."},
	}
	if d.PoolGate {
		sections = append(sections, settingSection{ID: "pool", Title: "Proxy pool", Group: settingsPool,
			Intro: "The free-proxy pool on the Proxies page. Switching it off sends every job direct, whatever its pool: rule says, and pauses list fetches and health checks; running jobs keep their proxies. Spread width and pieces per proxy apply to jobs that start after the change."})
	}
	for i := range sections {
		sec := &sections[i]
		for _, f := range fields {
			if f.Group != sec.Group {
				continue
			}
			row := settingRow{SettingField: f, Input: f.Value, Unit: settingUnits[f.Key], Note: settingNote(f)}
			if v, ok := form[f.Key]; ok {
				row.Input = v
			}
			row.Err = bad[f.Key]
			row.Checked = row.Input == "on"
			if row.Err != "" {
				sec.Error = "Nothing was saved: fix the values marked below."
			}
			sec.Fields = append(sec.Fields, row)
		}
		sec.Saved = saved == sec.ID && len(errs) == 0
	}
	d.Sections = sections
	return d
}

// settingNote says where a value comes from.
func settingNote(f SettingField) string {
	def := f.Default
	if f.EnvValue != "" {
		def = f.EnvValue
	}
	switch f.Source {
	case "saved":
		if f.EnvValue != "" {
			return "saved here · " + f.Env + " is " + f.EnvValue
		}
		return "saved here · default " + def
	case "env":
		return "from " + f.Env + " · default " + f.Default
	}
	if f.Env != "" {
		return f.Env + " not set"
	}
	return "built in"
}

// settingsRuntimeSave is POST /settings/runtime: one section's form. Only
// values that differ from the live ones are saved, so an untouched field
// keeps following the environment. A field's "reset" box drops its saved
// value instead.
func (s *Server) settingsRuntimeSave(w http.ResponseWriter, r *http.Request) {
	if s.d.Settings == nil {
		s.fail(w, r, http.StatusNotFound, "This server has no runtime settings.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	section := r.PostFormValue("section")
	if section != settingsDownloads && section != settingsPool {
		s.fail(w, r, http.StatusBadRequest, "Unknown settings section.")
		return
	}
	if section == settingsPool && s.d.Proxies == nil {
		s.fail(w, r, http.StatusBadRequest, "The proxy pool is disabled by HYDRA_POOL=off: there is nothing to change.")
		return
	}
	resets := r.PostForm["reset"]
	form := map[string]string{}
	values := map[string]string{}
	var reset []string
	for _, f := range s.d.Settings.Fields(r.Context()) {
		if f.Group != section {
			continue
		}
		if slices.Contains(resets, f.Key) {
			if f.Source == "saved" {
				reset = append(reset, f.Key)
			}
			continue
		}
		vs := r.PostForm[f.Key]
		if len(vs) == 0 {
			continue
		}
		v := strings.TrimSpace(vs[len(vs)-1]) // a switch posts a hidden "off", then "on" when checked
		form[f.Key] = v
		if v != f.Value {
			values[f.Key] = v
		}
	}
	if err := s.d.Settings.Update(r.Context(), values, reset); err != nil {
		var fe SettingErrors
		if errors.As(err, &fe) {
			s.renderSettings(w, r, http.StatusBadRequest, settingsData{Runtime: s.runtimeSettings(r, form, fe, "")})
			return
		}
		s.pageErr(w, r, err)
		return
	}
	title := "Saved, applied"
	body := "The new values are live."
	if len(values) == 0 && len(reset) == 0 {
		title, body = "No changes", "Every value was already in effect."
	}
	s.flashTo(w, r, "/settings?saved="+section+"#"+section, "ok", title, body)
}

// ---- API ----

type apiSettings struct {
	Settings []SettingField `json:"settings"`
	// Values is every live value by key, typed: numbers, booleans, strings.
	Values map[string]any `json:"values"`
}

func (s *Server) apiSettingsBody(r *http.Request) apiSettings {
	fields := s.d.Settings.Fields(r.Context())
	vals := map[string]any{}
	for _, f := range fields {
		switch f.Kind {
		case "int":
			n, _ := strconv.ParseInt(f.Value, 10, 64)
			vals[f.Key] = n
		case "bool":
			vals[f.Key] = f.Value == "on"
		default:
			vals[f.Key] = f.Value
		}
	}
	return apiSettings{Settings: fields, Values: vals}
}

// apiSettingsGet is GET /api/v1/settings.
func (s *Server) apiSettingsGet(w http.ResponseWriter, r *http.Request) {
	if s.d.Settings == nil {
		writeJSON(w, http.StatusNotFound, errBody("This server has no runtime settings."))
		return
	}
	writeJSON(w, http.StatusOK, s.apiSettingsBody(r))
}

// apiSettingsPut is PUT /api/v1/settings: {"values": {"jobs.perHost": 4,
// "pool.enabled": false, "pool.checkInterval": "5m"}, "reset": ["pool.max"]}.
// All or nothing; a rejected value answers 400 with every reason.
func (s *Server) apiSettingsPut(w http.ResponseWriter, r *http.Request) {
	if s.d.Settings == nil {
		writeJSON(w, http.StatusNotFound, errBody("This server has no runtime settings."))
		return
	}
	var body struct {
		Values map[string]json.RawMessage `json:"values"`
		Reset  []string                   `json:"reset"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		s.apiErr(w, r, err)
		return
	}
	values := map[string]string{}
	for k, raw := range body.Values {
		values[k] = jsonSettingText(raw)
	}
	if err := s.d.Settings.Update(r.Context(), values, body.Reset); err != nil {
		var fe SettingErrors
		if errors.As(err, &fe) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Nothing was saved: " + fe.Error(), "fields": []SettingError(fe)})
			return
		}
		s.apiErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.apiSettingsBody(r))
}

// jsonSettingText turns a JSON value into the text form Update takes.
func jsonSettingText(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		if b {
			return "on"
		}
		return "off"
	}
	return strings.TrimSpace(string(raw))
}
