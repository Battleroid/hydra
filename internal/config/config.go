// Package config reads the server configuration from the environment.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the server configuration.
type Config struct {
	Addr           string // HYDRA_ADDR (default :8080)
	PublicURL      string // HYDRA_PUBLIC_URL, e.g. https://hydra.example.com
	Library        string // HYDRA_LIBRARY, default /downloads
	DataDir        string // HYDRA_DATA, default /data (sqlite, session key)
	ConfigDir      string // HYDRA_CONFIG, default /config (rules.yaml)
	AdminPassword  string // HYDRA_ADMIN_PASSWORD
	SessionKey     []byte // HYDRA_SESSION_KEY (base64 or raw); generated into DataDir if unset
	APITokens      []string
	Proxy          string // HYDRA_PROXY
	BrowserURL     string // HYDRA_BROWSER_URL
	YtDlp          string // HYDRA_YTDLP: path, or "-" to disable; default "yt-dlp" on PATH
	Concurrency    int    // HYDRA_CONCURRENCY (3)
	PerHost        int    // HYDRA_PER_HOST (2)
	MaxAttempts    int    // HYDRA_MAX_ATTEMPTS (3)
	MaxHeight      int    // HYDRA_MAX_HEIGHT (0 = best)
	SkipAds        bool   // HYDRA_SKIP_ADS (true)
	SegmentConc    int    // HYDRA_SEGMENT_CONCURRENCY (8)
	BandwidthKiB   int    // HYDRA_BANDWIDTH: KiB/s across all downloads (0 = unlimited)
	LogLevel       string // HYDRA_LOG_LEVEL (info)
	TrustedProxy   []string
	InsecureNoAuth bool // HYDRA_INSECURE_NO_AUTH=1 allows an empty admin password
	ResolveTimeout time.Duration

	// Proxy pool. Nothing is fetched or leased until a source is configured
	// and a rule (or the default) picks a pool mode. Concurrency, PerHost,
	// SegmentConc, BandwidthKiB and the pool knobs below are the defaults of
	// the runtime settings (internal/settings), which the settings page can
	// override while the server runs.
	Pool              bool          // HYDRA_POOL: on (default) | off: no pool at all, and nothing to switch on in the UI
	PoolDirect        string        // HYDRA_POOL_DIRECT: never | fallback (default) | mix
	PoolDefault       string        // HYDRA_POOL_DEFAULT: off (default) | single | spread
	PoolSources       []string      // HYDRA_POOL_SOURCES: free-list URLs, optionally "socks5=https://..."
	PoolCheckURL      string        // HYDRA_POOL_CHECK_URL: HTTPS target of the health check
	PoolCheckInterval time.Duration // HYDRA_POOL_CHECK_INTERVAL (10m)
	PoolMax           int           // HYDRA_POOL_MAX (2000)
	PoolSpread        int           // HYDRA_POOL_SPREAD: proxies leased per spread job (8)
	PoolPerProxy      int           // HYDRA_POOL_PER_PROXY: pieces in flight per proxy (2)
}

// DefaultPoolCheckURL is Google's connectivity-check endpoint (what Android
// and Chrome probe): HTTPS on a global anycast front, an empty 204 body, no
// cookies, and stable for over a decade. Any HTTPS URL that answers 2xx works.
const DefaultPoolCheckURL = "https://www.gstatic.com/generate_204"

// RulesPath is the rule file location.
func (c Config) RulesPath() string { return filepath.Join(c.ConfigDir, "rules.yaml") }

// ProxiesPath is the hand-kept proxy list, reloaded when it changes.
func (c Config) ProxiesPath() string { return filepath.Join(c.ConfigDir, "proxies.txt") }

// DBPath is the SQLite database location.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, "hydra.db") }

// FromEnv reads the configuration. getenv is os.Getenv in production.
func FromEnv(getenv func(string) string) (Config, error) {
	str := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	var errs []error
	num := func(k string, def, lo, hi int) int {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s: want an integer in [%d,%d], got %q", k, lo, hi, v))
			return def
		}
		return n
	}
	boolean := func(k string, def bool) bool {
		switch strings.ToLower(strings.TrimSpace(getenv(k))) {
		case "":
			return def
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
		errs = append(errs, fmt.Errorf("%s: want a boolean", k))
		return def
	}
	c := Config{
		Addr:           str("HYDRA_ADDR", ":8080"),
		PublicURL:      strings.TrimRight(str("HYDRA_PUBLIC_URL", "http://localhost:8080"), "/"),
		Library:        str("HYDRA_LIBRARY", "/downloads"),
		DataDir:        str("HYDRA_DATA", "/data"),
		ConfigDir:      str("HYDRA_CONFIG", "/config"),
		AdminPassword:  getenv("HYDRA_ADMIN_PASSWORD"),
		APITokens:      splitList(getenv("HYDRA_API_TOKENS")),
		Proxy:          str("HYDRA_PROXY", ""),
		BrowserURL:     str("HYDRA_BROWSER_URL", ""),
		YtDlp:          str("HYDRA_YTDLP", ""),
		Concurrency:    num("HYDRA_CONCURRENCY", 3, 1, 32),
		PerHost:        num("HYDRA_PER_HOST", 2, 1, 32),
		MaxAttempts:    num("HYDRA_MAX_ATTEMPTS", 3, 1, 10),
		MaxHeight:      num("HYDRA_MAX_HEIGHT", 0, 0, 8640),
		SegmentConc:    num("HYDRA_SEGMENT_CONCURRENCY", 8, 1, 32),
		BandwidthKiB:   num("HYDRA_BANDWIDTH", 0, 0, 10_000_000),
		SkipAds:        boolean("HYDRA_SKIP_ADS", true),
		LogLevel:       strings.ToLower(str("HYDRA_LOG_LEVEL", "info")),
		TrustedProxy:   splitList(getenv("HYDRA_TRUSTED_PROXIES")),
		InsecureNoAuth: boolean("HYDRA_INSECURE_NO_AUTH", false),
		ResolveTimeout: time.Duration(num("HYDRA_RESOLVE_TIMEOUT", 90, 10, 600)) * time.Second,

		Pool:         boolean("HYDRA_POOL", true),
		PoolDirect:   strings.ToLower(str("HYDRA_POOL_DIRECT", "fallback")),
		PoolDefault:  strings.ToLower(str("HYDRA_POOL_DEFAULT", "off")),
		PoolSources:  splitList(getenv("HYDRA_POOL_SOURCES")),
		PoolCheckURL: str("HYDRA_POOL_CHECK_URL", DefaultPoolCheckURL),
		PoolMax:      num("HYDRA_POOL_MAX", 2000, 10, 50000),
		PoolSpread:   num("HYDRA_POOL_SPREAD", 8, 1, 64),
		PoolPerProxy: num("HYDRA_POOL_PER_PROXY", 2, 1, 16),
	}
	c.PoolCheckInterval = 10 * time.Minute
	if v := strings.TrimSpace(getenv("HYDRA_POOL_CHECK_INTERVAL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 30*time.Second || d > 24*time.Hour {
			errs = append(errs, fmt.Errorf("HYDRA_POOL_CHECK_INTERVAL: want a duration from 30s to 24h such as 10m, got %q", v))
		} else {
			c.PoolCheckInterval = d
		}
	}
	switch c.PoolDefault {
	case "off", "single", "spread":
	default:
		errs = append(errs, fmt.Errorf("HYDRA_POOL_DEFAULT: want off, single or spread, got %q", c.PoolDefault))
	}
	switch c.PoolDirect {
	case "never", "fallback", "mix":
	default:
		errs = append(errs, fmt.Errorf("HYDRA_POOL_DIRECT: want never, fallback or mix, got %q", c.PoolDirect))
	}
	if u, err := url.Parse(c.PoolCheckURL); err != nil || u.Scheme != "https" || u.Host == "" {
		errs = append(errs, fmt.Errorf("HYDRA_POOL_CHECK_URL: want an absolute https URL (the check proves a TLS tunnel), got %q", c.PoolCheckURL))
	}
	for _, s := range c.PoolSources {
		if err := ValidPoolSource(s); err != nil {
			errs = append(errs, fmt.Errorf("HYDRA_POOL_SOURCES: %w", err))
		}
	}
	if u, err := url.Parse(c.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Errorf("HYDRA_PUBLIC_URL: want an absolute http(s) URL, got %q", c.PublicURL))
	}
	if c.Proxy != "" {
		if err := ValidProxy(c.Proxy); err != nil {
			errs = append(errs, fmt.Errorf("HYDRA_PROXY: %w", err))
		}
	}
	if c.AdminPassword == "" && !c.InsecureNoAuth {
		errs = append(errs, errors.New("HYDRA_ADMIN_PASSWORD is required (or set HYDRA_INSECURE_NO_AUTH=1 on a trusted network)"))
	}
	if k := strings.TrimSpace(getenv("HYDRA_SESSION_KEY")); k != "" {
		if b, err := base64.StdEncoding.DecodeString(k); err == nil && len(b) >= 32 {
			c.SessionKey = b
		} else if len(k) >= 32 {
			c.SessionKey = []byte(k)
		} else {
			errs = append(errs, errors.New("HYDRA_SESSION_KEY: want at least 32 bytes (raw or base64)"))
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("HYDRA_LOG_LEVEL: want debug|info|warn|error, got %q", c.LogLevel))
	}
	return c, errors.Join(errs...)
}

// ValidProxy checks a proxy URL: http, https, socks5 or socks5h with a port.
func ValidProxy(p string) error {
	u, err := url.Parse(p)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("unsupported scheme %q (want http, https, socks5, socks5h)", u.Scheme)
	}
	if u.Hostname() == "" || u.Port() == "" {
		return fmt.Errorf("want host:port in %q", p)
	}
	return nil
}

// ValidPoolSource checks a free-list source: an http(s) URL, optionally
// prefixed with the scheme its bare ip:port lines use ("socks5=https://...").
func ValidPoolSource(s string) error {
	if scheme, rest, ok := strings.Cut(s, "="); ok && !strings.Contains(scheme, "/") {
		switch scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("%q: unsupported scheme prefix %q (want http, https, socks5, socks5h)", s, scheme)
		}
		s = rest
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is not an http(s) URL", s)
	}
	return nil
}

// EnsureSessionKey loads or creates a persistent session key in DataDir when
// none was configured, so sessions survive restarts.
func (c *Config) EnsureSessionKey() error {
	if len(c.SessionKey) > 0 {
		return nil
	}
	p := filepath.Join(c.DataDir, "session.key")
	if b, err := os.ReadFile(p); err == nil {
		if k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b))); err == nil && len(k) >= 32 {
			c.SessionKey = k
			return nil
		}
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(base64.StdEncoding.EncodeToString(k)+"\n"), 0o600); err != nil {
		return fmt.Errorf("write session key: %w", err)
	}
	c.SessionKey = k
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
