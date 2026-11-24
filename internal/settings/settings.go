// Package settings holds the runtime settings: the limits and proxy-pool
// knobs that can change while the server runs.
//
// Every setting has three layers. The built-in default, the environment
// variable (read once at start), and a value saved from the UI or the API
// (the settings table). The saved value wins; resetting a setting deletes it,
// so the environment or the default applies again. Changes apply at once:
// Update notifies every subscriber (the queue, the proxy pool) before it
// returns.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// Keys.
const (
	JobsTotal      = "jobs.total"
	JobsPerHost    = "jobs.perHost"
	JobsSegments   = "jobs.segments"
	JobsBandwidth  = "jobs.bandwidthKiB"
	PoolEnabled    = "pool.enabled"
	PoolDefault    = "pool.default"
	PoolDirect     = "pool.direct"
	PoolSpread     = "pool.spread"
	PoolPerProxy   = "pool.perProxy"
	PoolCheckEvery = "pool.checkInterval"
	PoolMax        = "pool.max"
)

// Groups, for the settings page.
const (
	GroupDownloads = "downloads"
	GroupPool      = "pool"
)

// Direct-connection modes (pool.direct and a rule's direct: key).
const (
	DirectNever    = "never"    // pool jobs only ever use pool proxies (fail when they fail)
	DirectFallback = "fallback" // pieces the proxies cannot carry go direct
	DirectMix      = "mix"      // spread: the direct connection is one more carrier
)

// Sources of a value.
const (
	SourceDefault = "default"
	SourceEnv     = "env"
	SourceSaved   = "saved"
)

// Kinds of value.
const (
	KindInt      = "int"
	KindBool     = "bool"
	KindEnum     = "enum"
	KindDuration = "duration"
)

// Values is one consistent set of live values.
type Values struct {
	Jobs         int // concurrent jobs in all
	PerHost      int // concurrent jobs per page host
	Segments     int // segment and range requests in flight per job
	BandwidthKiB int // KiB/s across all downloads; 0 = unlimited

	PoolEnabled   bool
	PoolDefault   string // off | single | spread
	PoolDirect    string // never | fallback | mix
	PoolSpread    int
	PoolPerProxy  int
	PoolCheck     time.Duration
	PoolMax       int
	PoolAvailable bool // HYDRA_POOL: the pool was started at all
}

// Option is one choice of an enum setting.
type Option struct{ Value, Label string }

// spec describes one setting.
type spec struct {
	key, group, label, help string
	env                     string
	kind                    string
	def                     string
	min, max                int64 // ints: the range; durations: seconds
	options                 []Option
	apply                   func(v *Values, s string)
}

var specs = []spec{
	{key: JobsTotal, group: GroupDownloads, label: "Jobs at once", env: "HYDRA_CONCURRENCY", kind: KindInt, def: "3", min: 1, max: 32,
		help:  "Downloads that run at the same time, across all sites.",
		apply: func(v *Values, s string) { v.Jobs = atoi(s) }},
	{key: JobsPerHost, group: GroupDownloads, label: "Jobs per site", env: "HYDRA_PER_HOST", kind: KindInt, def: "2", min: 1, max: 32,
		help:  "Downloads from one page host that run at the same time.",
		apply: func(v *Values, s string) { v.PerHost = atoi(s) }},
	{key: JobsSegments, group: GroupDownloads, label: "Segments per job", env: "HYDRA_SEGMENT_CONCURRENCY", kind: KindInt, def: "8", min: 1, max: 32,
		help:  "Segments or byte ranges one download fetches in parallel. Applies to downloads that start after the change.",
		apply: func(v *Values, s string) { v.Segments = atoi(s) }},
	{key: JobsBandwidth, group: GroupDownloads, label: "Bandwidth cap", env: "HYDRA_BANDWIDTH", kind: KindInt, def: "0", min: 0, max: 10_000_000,
		help:  "KiB/s shared by every running download; 0 is unlimited. Applies at once.",
		apply: func(v *Values, s string) { v.BandwidthKiB = atoi(s) }},

	{key: PoolEnabled, group: GroupPool, label: "Use the proxy pool", kind: KindBool, def: "on",
		help:  "Off: every job goes direct (or through its rule's proxy) whatever its pool: rule says, and list fetches and health checks pause.",
		apply: func(v *Values, s string) { v.PoolEnabled = s == "on" }},
	{key: PoolDefault, group: GroupPool, label: "Default mode", env: "HYDRA_POOL_DEFAULT", kind: KindEnum, def: "off",
		options: []Option{{"off", "off: rules opt in"}, {"single", "single: one proxy per job"}, {"spread", "spread: pieces over several proxies"}},
		help:    "The pool mode of rules without a pool: key.",
		apply:   func(v *Values, s string) { v.PoolDefault = s }},
	{key: PoolDirect, group: GroupPool, label: "Direct connection", env: "HYDRA_POOL_DIRECT", kind: KindEnum, def: DirectFallback,
		options: []Option{{DirectNever, "never: proxies only"}, {DirectFallback, "fallback: when the proxies fail"}, {DirectMix, "mix: one more carrier in spread"}},
		help:    "Whether pool jobs may use this server's own connection. A rule's direct: key overrides it.",
		apply:   func(v *Values, s string) { v.PoolDirect = s }},
	{key: PoolSpread, group: GroupPool, label: "Spread width", env: "HYDRA_POOL_SPREAD", kind: KindInt, def: "8", min: 1, max: 64,
		help:  "Proxies one spread job leases. Applies to jobs that start after the change.",
		apply: func(v *Values, s string) { v.PoolSpread = atoi(s) }},
	{key: PoolPerProxy, group: GroupPool, label: "Pieces per proxy", env: "HYDRA_POOL_PER_PROXY", kind: KindInt, def: "2", min: 1, max: 16,
		help:  "Pieces in flight on one proxy (and on the direct connection in mix). Applies to jobs that start after the change.",
		apply: func(v *Values, s string) { v.PoolPerProxy = atoi(s) }},
	{key: PoolCheckEvery, group: GroupPool, label: "Check interval", env: "HYDRA_POOL_CHECK_INTERVAL", kind: KindDuration, def: "10m", min: 30, max: 24 * 3600,
		help:  "How often a healthy proxy is checked again, from 30s to 24h.",
		apply: func(v *Values, s string) { d, _ := time.ParseDuration(s); v.PoolCheck = d }},
	{key: PoolMax, group: GroupPool, label: "Pool size cap", env: "HYDRA_POOL_MAX", kind: KindInt, def: "2000", min: 10, max: 50000,
		help:  "The most proxies the pool keeps. Lowering it stops new ones being added; none are dropped.",
		apply: func(v *Values, s string) { v.PoolMax = atoi(s) }},
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func specFor(key string) *spec {
	for i := range specs {
		if specs[i].key == key {
			return &specs[i]
		}
	}
	return nil
}

// Keys lists every setting key in display order.
func Keys() []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.key
	}
	return out
}

// normalize checks a value in its text form and returns the canonical text.
func (s *spec) normalize(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch s.kind {
	case KindInt:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < s.min || n > s.max {
			return "", fmt.Errorf("want a whole number from %d to %d, got %q", s.min, s.max, raw)
		}
		return strconv.FormatInt(n, 10), nil
	case KindBool:
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return "on", nil
		case "0", "false", "no", "off":
			return "off", nil
		}
		return "", fmt.Errorf("want on or off, got %q", raw)
	case KindEnum:
		v = strings.ToLower(v)
		for _, o := range s.options {
			if o.Value == v {
				return v, nil
			}
		}
		vals := make([]string, len(s.options))
		for i, o := range s.options {
			vals[i] = o.Value
		}
		return "", fmt.Errorf("want one of %s, got %q", strings.Join(vals, ", "), raw)
	case KindDuration:
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Duration(s.min)*time.Second || d > time.Duration(s.max)*time.Second {
			return "", fmt.Errorf("want a duration from %s to %s such as 10m, got %q", fmtDur(time.Duration(s.min)*time.Second), fmtDur(time.Duration(s.max)*time.Second), raw)
		}
		return fmtDur(d), nil
	}
	return "", errors.New("unknown kind")
}

// fmtDur prints 10m rather than 10m0s.
func fmtDur(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Store persists saved values (store.Store).
type Store interface {
	Settings(ctx context.Context) (map[string]json.RawMessage, error)
	PutSettings(ctx context.Context, values map[string]json.RawMessage, reset []string) error
}

// Field is one setting as the settings page shows it.
type Field struct {
	Key, Group, Label, Help string
	Kind                    string
	Value                   string // live, canonical text
	Default                 string // built-in
	Env                     string // variable name, "" if none
	EnvValue                string // what the environment set, "" if unset
	Source                  string // default | env | saved
	Min, Max                int64
	Options                 []Option
}

// FieldError is a rejected value.
type FieldError struct{ Key, Msg string }

func (e FieldError) Error() string { return e.Key + ": " + e.Msg }

// Errors are the rejected values of one Update. It wraps core.ErrInvalid.
type Errors []FieldError

func (e Errors) Error() string {
	parts := make([]string, len(e))
	for i, f := range e {
		parts[i] = f.Error()
	}
	return strings.Join(parts, "; ")
}

// Unwrap makes errors.Is(err, core.ErrInvalid) hold.
func (e Errors) Unwrap() error { return core.ErrInvalid }

// Manager holds the live values.
type Manager struct {
	st        Store
	available bool
	env       map[string]string // canonical env values by key

	mu    sync.Mutex // serialises Update; guards saved and subs
	saved map[string]string
	subs  []func(old, cur Values)
	cur   atomic.Pointer[Values]
	logf  func(format string, args ...any)
}

// Options configure New.
type Options struct {
	Store  Store                // nil: nothing persists
	Getenv func(string) string  // os.Getenv; nil: no environment
	Pool   bool                 // HYDRA_POOL: the pool exists
	Logf   func(string, ...any) // a saved value no longer valid is reported here
}

// New reads the environment and the saved values. A bad environment value
// is an error (config.FromEnv reports the same); a saved value that is no
// longer valid is dropped with a log line.
func New(ctx context.Context, o Options) (*Manager, error) {
	if o.Getenv == nil {
		o.Getenv = func(string) string { return "" }
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	m := &Manager{st: o.Store, available: o.Pool, env: map[string]string{}, saved: map[string]string{}, logf: o.Logf}
	var errs []error
	for i := range specs {
		s := &specs[i]
		if s.env == "" {
			continue
		}
		raw := strings.TrimSpace(o.Getenv(s.env))
		if raw == "" {
			continue
		}
		v, err := s.normalize(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.env, err))
			continue
		}
		m.env[s.key] = v
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if m.st != nil {
		rows, err := m.st.Settings(ctx)
		if err != nil {
			return nil, err
		}
		for k, raw := range rows {
			s := specFor(k)
			if s == nil {
				continue
			}
			v, err := s.normalize(jsonText(raw))
			if err != nil {
				o.Logf("settings: ignoring saved %s: %v", k, err)
				continue
			}
			m.saved[k] = v
		}
	}
	m.cur.Store(m.compute())
	return m, nil
}

// jsonText turns a JSON value into the text form normalize reads: a string's
// contents, or the literal (numbers, booleans).
func jsonText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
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

// textJSON is the stored form of a canonical value.
func (s *spec) textJSON(v string) json.RawMessage {
	switch s.kind {
	case KindInt:
		return json.RawMessage(v)
	case KindBool:
		if v == "on" {
			return json.RawMessage("true")
		}
		return json.RawMessage("false")
	}
	b, _ := json.Marshal(v)
	return b
}

// value returns the effective text of a key and its source. Caller holds mu
// (or is New).
func (m *Manager) value(s *spec) (string, string) {
	if v, ok := m.saved[s.key]; ok {
		return v, SourceSaved
	}
	if v, ok := m.env[s.key]; ok {
		return v, SourceEnv
	}
	return s.def, SourceDefault
}

func (m *Manager) compute() *Values {
	v := &Values{PoolAvailable: m.available}
	for i := range specs {
		s := &specs[i]
		text, _ := m.value(s)
		s.apply(v, text)
	}
	return v
}

// Get returns the live values.
func (m *Manager) Get() Values { return *m.cur.Load() }

// Fields lists every setting with its live value and where it comes from.
func (m *Manager) Fields() []Field {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Field, 0, len(specs))
	for i := range specs {
		s := &specs[i]
		v, src := m.value(s)
		out = append(out, Field{Key: s.key, Group: s.group, Label: s.label, Help: s.help, Kind: s.kind,
			Value: v, Default: s.def, Env: s.env, EnvValue: m.env[s.key], Source: src,
			Min: s.min, Max: s.max, Options: slices.Clone(s.options)})
	}
	return out
}

// Subscribe registers fn, called after every Update that changed a value,
// with the values before and after. It is called synchronously, in
// registration order, from the Update.
func (m *Manager) Subscribe(fn func(old, cur Values)) {
	m.mu.Lock()
	m.subs = append(m.subs, fn)
	m.mu.Unlock()
}

// Update saves values (text by key) and resets keys to their default (or
// environment) value, all or nothing: every value is checked before any is
// saved, and the errors come back together as Errors. Subscribers run before
// Update returns, so the change is live when it does.
func (m *Manager) Update(ctx context.Context, values map[string]string, reset []string) error {
	var bad Errors
	clean := map[string]string{}
	for _, k := range sortedKeys(values) {
		s := specFor(k)
		if s == nil {
			bad = append(bad, FieldError{k, "unknown setting"})
			continue
		}
		v, err := s.normalize(values[k])
		if err != nil {
			bad = append(bad, FieldError{k, err.Error()})
			continue
		}
		clean[k] = v
	}
	for _, k := range reset {
		if specFor(k) == nil {
			bad = append(bad, FieldError{k, "unknown setting"})
		} else if _, both := clean[k]; both {
			bad = append(bad, FieldError{k, "both set and reset"})
		}
	}
	if len(bad) > 0 {
		return bad
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st != nil {
		rows := map[string]json.RawMessage{}
		for k, v := range clean {
			rows[k] = specFor(k).textJSON(v)
		}
		if err := m.st.PutSettings(ctx, rows, reset); err != nil {
			return fmt.Errorf("save settings: %w", err)
		}
	}
	for k, v := range clean {
		m.saved[k] = v
	}
	for _, k := range reset {
		delete(m.saved, k)
	}
	old := *m.cur.Load()
	cur := m.compute()
	m.cur.Store(cur)
	if old != *cur {
		for _, fn := range m.subs {
			fn(old, *cur)
		}
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// JSONText converts a JSON value from the API to the text form Update takes.
func JSONText(raw json.RawMessage) string { return jsonText(raw) }

// Defaults is Values with nothing from the environment or the store, for
// tests and tools.
func Defaults() Values {
	m := &Manager{available: true, env: map[string]string{}, saved: map[string]string{}}
	return *m.compute()
}
