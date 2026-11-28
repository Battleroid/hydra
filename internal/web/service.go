package web

import (
	"context"
	"io"
	"net/netip"
	"strings"
	"time"

	"github.com/Battleroid/hydra/internal/core"
)

// The web layer talks to the rest of the app only through these interfaces,
// so it can be built and tested against fakes. cmd/hydra wires the real ones
// (queue.Manager, router-backed rules, library.FS).

// JobFilter narrows and orders a job listing. Zero values mean "any". The
// fields are those of store.Filter, in the same order: queue.Manager.List
// converts one to the other, so keep the two in step.
type JobFilter struct {
	Status     []core.Status
	Host       string   // exact host match
	Hosts      []string // any of these hosts
	NotHosts   []string
	Rules      []string // any of these rule names (case-insensitive)
	NotRules   []string
	Kinds      []string // any of hls, dash, direct
	NotKinds   []string
	AddedIn    [][2]time.Time // [from, to) windows on the creation time; a zero end is open. All must hold.
	AddedNot   [][2]time.Time // none may hold
	SizeIn     [][2]int64     // [min, max] bytes, inclusive; a negative max is open. All must hold.
	SizeNot    [][2]int64     // none may hold
	Query      string         // free text over title, page URL, dest path
	Terms      []string       // more free text, each its own substring
	NotTerms   []string       // free text that must not occur
	ShowHidden bool
	Sort       string // one of SortKeys; "" lists newest first
	Desc       bool
	Limit      int // default 50
	Offset     int
}

// Jobs is the queue.
type Jobs interface {
	Submit(ctx context.Context, req core.Request) (*core.Job, error)
	List(ctx context.Context, f JobFilter) (jobs []core.Job, total int, err error)
	Get(ctx context.Context, id string) (*core.Job, error) // ErrNotFound
	Attempts(ctx context.Context, id string) ([]core.Attempt, error)
	Logs(ctx context.Context, id string, limit int) ([]core.LogLine, error)

	Retry(ctx context.Context, id string) error
	Pause(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
	Cancel(ctx context.Context, id string) error
	SetHidden(ctx context.Context, id string, hidden bool) error
	// Delete removes the job; removeFile also deletes its output.
	Delete(ctx context.Context, id string, removeFile bool) error

	// Subscribe streams events until cancel is called. The channel is
	// buffered; a slow subscriber gets a {Type:"resync"} event and should
	// reload instead of trusting deltas.
	Subscribe() (events <-chan core.Event, cancel func())

	// Stats for the dashboard tiles.
	Stats(ctx context.Context) (Stats, error)
}

// Stats summarises the queue.
type Stats struct {
	Queued, Active, Done, Failed int
	BytesToday                   int64
	SpeedBps                     float64 // sum over active jobs
	// Running jobs hold a slot; Slots and PerHost are the live limits
	// (0: not known).
	Running, Slots, PerHost int
}

// RulePreview is the dry-run result for a URL against the rule set.
type RulePreview struct {
	Rule     string            `json:"rule"`
	Captures map[string]string `json:"captures"`
	Vars     map[string]string `json:"vars"`
	Path     string            `json:"path"` // relative to the library root
	Proxy    string            `json:"proxy,omitempty"`
	Error    string            `json:"error,omitempty"`
}

// Rules is the download router's rule file.
type Rules interface {
	Text() (string, error)
	// Save validates and atomically replaces the rule file. A validation
	// error is returned with line context and nothing is written.
	Save(text string) error
	// Test renders the destination for a URL. text, when non-empty, is an
	// unsaved rule file to test instead of the live one (editor preview).
	// vars are sample values for ext, height, etc.
	Test(text, pageURL, title string, vars map[string]string) RulePreview
}

// Entry is one file or directory in the library.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"` // relative to the root, slash-separated
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
}

// Tally is the size of a file or folder tree: what deleting it takes.
type Tally struct {
	Files int   `json:"files"`
	Dirs  int   `json:"dirs"` // folders below the one asked about
	Bytes int64 `json:"bytes"`
	// Busy is set when the tree holds a download's work folder: RemoveAll refuses it.
	Busy bool `json:"busy,omitempty"`
}

// Library is the mounted download root. Every path is relative and
// sandboxed; escaping the root is an error.
type Library interface {
	List(rel string) ([]Entry, error)
	Stat(rel string) (Entry, error)
	Open(rel string) (io.ReadSeekCloser, Entry, error)
	// Move renames a file or directory inside the root, creating parent
	// directories. It refuses to overwrite.
	Move(from, to string) error
	// Remove deletes a file, a symlink (never its target) or an empty folder.
	Remove(rel string) error
	// RemoveAll deletes a folder with everything in it. It never takes the
	// root, never follows a symlink, and refuses (ErrInvalid, with a message
	// for the user) a folder holding a download's .hydra-* work folder.
	RemoveAll(rel string) error
	// Tally counts what RemoveAll(rel) would delete, for the confirmation.
	Tally(rel string) (Tally, error)
	Usage() (used, free int64, err error)
}

// Tokens are API tokens for clients (userscript, extension).
type Tokens interface {
	List(ctx context.Context) ([]Token, error)
	// Create returns the plaintext once; only a hash is stored.
	Create(ctx context.Context, name string) (plaintext string, t Token, err error)
	Revoke(ctx context.Context, id string) error
	// Check returns the token for a presented plaintext, or ErrNotFound.
	Check(ctx context.Context, plaintext string) (Token, error)
}

// Token is an API token's public record.
type Token struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"` // first chars, for recognising it
	CreatedAt time.Time  `json:"createdAt"`
	LastUsed  *time.Time `json:"lastUsed,omitempty"`
	FromEnv   bool       `json:"fromEnv,omitempty"` // HYDRA_API_TOKENS; cannot be revoked in the UI
}

// System reports environment status for the settings page.
type System interface {
	Info(ctx context.Context) SystemInfo
}

// SystemInfo is what the settings page shows about the runtime.
type SystemInfo struct {
	Version     string `json:"version"`
	FFmpeg      string `json:"ffmpeg"`  // version line, or "" if missing
	YtDlp       string `json:"ytdlp"`   // version, or ""
	Browser     string `json:"browser"` // sidecar status: "", "connected", or an error
	Proxy       string `json:"proxy,omitempty"`
	LibraryRoot string `json:"libraryRoot"`
	Concurrency int    `json:"concurrency"`
	PerHost     int    `json:"perHost"`
	PublicURL   string `json:"publicUrl"` // baked into the served userscript
}

// Deps bundles everything the web server needs.
type Deps struct {
	Jobs    Jobs
	Rules   Rules
	Library Library
	Tokens  Tokens
	System  System
	// Proxies is optional (nil: no pool, HYDRA_POOL=off: the Proxies page
	// and the pool settings are hidden).
	Proxies Proxies
	// Settings is optional (nil: the settings page shows no runtime settings).
	Settings Settings

	// AdminPassword protects the UI. Empty disables the UI login (and the
	// server refuses to start unless HYDRA_INSECURE_NO_AUTH=1).
	AdminPassword string
	// SessionKey signs session and CSRF cookies (32+ random bytes).
	SessionKey []byte
	// PublicURL is the external origin, e.g. https://hydra.example.com.
	PublicURL string
	// Userscript is the userscript source served at /userscript/hydra.user.js
	// with {{SERVER_URL}} replaced by PublicURL.
	Userscript []byte
	// TrustedProxies are reverse proxies (CIDRs) whose X-Forwarded-For is
	// believed when working out the client address for rate limits.
	TrustedProxies []netip.Prefix
}

// Proxies is the download proxy pool behind the Proxies page and
// /api/v1/proxies. Deps.Proxies may be nil: the page then says the pool is
// unavailable and the API answers 404. Types are in pages_proxies.go.
type Proxies interface {
	Stats(ctx context.Context) (ProxyStats, error)
	// List returns every proxy (the pool is capped, a few thousand at most).
	List(ctx context.Context) ([]ProxyInfo, error)
	// Add parses pasted text, one proxy per line (ip:port, host:port or
	// scheme://[user:pass@]host:port), into the manual source.
	Add(ctx context.Context, text string) (ProxyAddResult, error)
	// Delete removes proxies; an unknown id is core.ErrNotFound.
	Delete(ctx context.Context, ids []string) error
	SetDisabled(ctx context.Context, id string, disabled bool) error
	// Check queues health checks; no ids means every proxy.
	Check(ctx context.Context, ids []string) error
	Sources(ctx context.Context) ([]ProxySource, error)
	// AddSource adds a free-list URL (optionally "socks5=https://..."); a bad
	// one is core.ErrInvalid.
	AddSource(ctx context.Context, url string) error
	// RemoveSource drops a list and the proxies only it supplied. Unknown is
	// core.ErrNotFound; one set in HYDRA_POOL_SOURCES is core.ErrInvalid.
	RemoveSource(ctx context.Context, url string) error
	// ReloadSource fetches a list again now (all lists when url is ""), so
	// proxies it could not add before, the pool being full say, get another
	// chance. Unknown is core.ErrNotFound.
	ReloadSource(ctx context.Context, url string) error
}

// Settings are the runtime settings behind the settings page and
// /api/v1/settings: limits and proxy-pool knobs that apply without a restart.
type Settings interface {
	// Fields lists every setting with its live value and where it comes from.
	Fields(ctx context.Context) []SettingField
	// Update saves values (text by key, e.g. "6", "on", "10m") and resets
	// keys to their default or environment value, all or nothing. Rejected
	// values come back as SettingErrors (which is core.ErrInvalid). The change
	// is live when Update returns.
	Update(ctx context.Context, values map[string]string, reset []string) error
}

// SettingField is one runtime setting.
type SettingField struct {
	Key      string          `json:"key"`
	Group    string          `json:"group"` // downloads | pool
	Label    string          `json:"label"`
	Help     string          `json:"help"`
	Kind     string          `json:"kind"` // int | bool | enum | duration
	Value    string          `json:"value"`
	Default  string          `json:"default"`
	Env      string          `json:"env,omitempty"`      // the variable that sets its default
	EnvValue string          `json:"envValue,omitempty"` // what the environment set
	Source   string          `json:"source"`             // default | env | saved
	Min      int64           `json:"min,omitempty"`
	Max      int64           `json:"max,omitempty"`
	Options  []SettingOption `json:"options,omitempty"`
}

// SettingOption is one choice of an enum setting.
type SettingOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// SettingError is one rejected value.
type SettingError struct {
	Key string `json:"key"`
	Msg string `json:"message"`
}

// SettingErrors are the rejected values of an update.
type SettingErrors []SettingError

func (e SettingErrors) Error() string {
	parts := make([]string, len(e))
	for i, f := range e {
		parts[i] = f.Key + ": " + f.Msg
	}
	return strings.Join(parts, "; ")
}

// Unwrap makes errors.Is(err, core.ErrInvalid) hold.
func (e SettingErrors) Unwrap() error { return core.ErrInvalid }
