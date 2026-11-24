// Command hydra is the hls-hydra download server.
//
//	hydra serve                       run the server (default)
//	hydra healthcheck                 exit 0 when the local server answers /healthz
//	hydra rules test <url> [title]    show which rule matches and the destination
//	hydra token create <name>         mint an API token and print it once
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Battleroid/hls-hydra/clients"
	"github.com/Battleroid/hls-hydra/internal/config"
	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/library"
	"github.com/Battleroid/hls-hydra/internal/media"
	"github.com/Battleroid/hls-hydra/internal/proxypool"
	"github.com/Battleroid/hls-hydra/internal/queue"
	"github.com/Battleroid/hls-hydra/internal/router"
	"github.com/Battleroid/hls-hydra/internal/settings"
	"github.com/Battleroid/hls-hydra/internal/store"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "healthcheck":
		err = healthcheck()
	case "rules":
		err = rulesCmd(args)
	case "token":
		err = tokenCmd(args)
	case "version", "--version", "-v":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q (serve | healthcheck | rules test <url> | token create <name> | version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hydra:", err)
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func serve() error {
	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	slog.SetDefault(log)
	for _, d := range []string{cfg.DataDir, cfg.ConfigDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	if err := cfg.EnsureSessionKey(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if media.FFmpegPath() == "" {
		log.Warn("ffmpeg not found; HLS/DASH downloads will fail")
	}
	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	lib, err := library.New(cfg.Library)
	if err != nil {
		return err
	}
	go media.SweepStaleWorkDirs(cfg.Library)

	eng, err := router.NewEngine(cfg.RulesPath())
	if err != nil {
		return fmt.Errorf("rules: %w", err)
	}
	go eng.Watch(ctx)

	set, err := settings.New(ctx, settings.Options{
		Store: st, Getenv: os.Getenv, Pool: cfg.Pool,
		Logf: func(f string, a ...any) { log.Warn(fmt.Sprintf(f, a...)) },
	})
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	live := set.Get
	v := live()
	media.SetBandwidthLimit(v.BandwidthKiB)

	// HYDRA_POOL=off: no pool at all. Rules that ask for one go direct, and
	// the UI has no Proxies page or pool settings.
	var pool *proxypool.Pool
	var opener queue.PoolOpener
	var proxies web.Proxies
	if cfg.Pool {
		pool, err = proxypool.New(ctx, proxypool.Options{
			Store: st, Sources: cfg.PoolSources, File: cfg.ProxiesPath(),
			CheckURL: cfg.PoolCheckURL, CheckInterval: v.PoolCheck,
			Max: v.PoolMax, PerProxy: v.PoolPerProxy, Log: log.With("pkg", "proxypool"),
		})
		if err != nil {
			return fmt.Errorf("proxy pool: %w", err)
		}
		pool.SetLive(poolLive(v))
		pool.Start(ctx)
		defer pool.Close() // after the queue (defers run in reverse), so leases are back
		opener, proxies = poolOpener(pool, live), proxiesAdapter{pool}
	} else {
		log.Info("proxy pool disabled (HYDRA_POOL=off): rules that ask for it go direct")
	}

	q := queue.New(queue.Options{
		Store:          st,
		Router:         routerAdapter(eng, live),
		Resolve:        resolverAdapter(cfg, extractHooks()),
		Download:       downloaderAdapter(cfg, live),
		RemoveFile:     lib.Remove,
		DiscardWork:    discardWork(cfg),
		IsExpired:      isExpired,
		IsPermanent:    isPermanent,
		Pool:           opener,
		IsIPBound:      isIPBound,
		IsProxyFailure: isProxyFailure,
		Concurrency:    v.Jobs,
		PerHost:        v.PerHost,
		MaxAttempts:    cfg.MaxAttempts,
		Quality:        core.Quality{MaxHeight: cfg.MaxHeight},
		SkipAds:        cfg.SkipAds,
		Logf:           func(f string, a ...any) { log.Warn(fmt.Sprintf(f, a...)) },
	})
	// A saved change applies here, before the settings page hears "saved".
	set.Subscribe(applySettings(q, pool, log))
	if err := q.Start(ctx); err != nil {
		return err
	}
	defer q.Close()

	trusted, err := parsePrefixes(cfg.TrustedProxy)
	if err != nil {
		return fmt.Errorf("HYDRA_TRUSTED_PROXIES: %w", err)
	}
	h, err := web.New(web.Deps{
		Jobs: q, Rules: eng, Library: lib,
		Tokens:        tokens{store.NewTokenService(st, cfg.APITokens)},
		System:        newSystem(cfg, live, version),
		Proxies:       proxies,
		Settings:      settingsAdapter{m: set, pool: cfg.Pool},
		AdminPassword: cfg.AdminPassword, SessionKey: cfg.SessionKey,
		PublicURL: cfg.PublicURL, Userscript: clients.Userscript,
		TrustedProxies: trusted,
	})
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("hydra listening", "addr", cfg.Addr, "public", cfg.PublicURL, "library", cfg.Library, "version", version)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if sh, ok := h.(interface{ Shutdown() }); ok {
		sh.Shutdown() // end SSE streams so Shutdown does not wait on them
	}
	_ = srv.Shutdown(sctx)
	return nil
}

func healthcheck() error {
	addr := os.Getenv("HYDRA_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: HTTP %d", resp.StatusCode)
	}
	return nil
}

func rulesCmd(args []string) error {
	if len(args) < 2 || args[0] != "test" {
		return errors.New("usage: hydra rules test <url> [title] [key=value ...]")
	}
	cfg, _ := config.FromEnv(os.Getenv) // only paths are needed; auth errors don't matter here
	title := ""
	vars := map[string]string{}
	for _, a := range args[2:] {
		if k, v, ok := strings.Cut(a, "="); ok {
			vars[k] = v
		} else if title == "" {
			title = a
		}
	}
	p, err := router.DryRun(cfg.RulesPath(), args[1], title, vars)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(p)
}

func tokenCmd(args []string) error {
	if len(args) < 2 || args[0] != "create" {
		return errors.New("usage: hydra token create <name>")
	}
	cfg, _ := config.FromEnv(os.Getenv)
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	plain, _, err := store.NewTokenService(st, nil).Create(ctx, strings.Join(args[1:], " "))
	if err != nil {
		return err
	}
	fmt.Println(plain)
	return nil
}

// applySettings is the settings subscriber: it puts a saved change into
// effect (queue limits, the bandwidth cap, the pool's knobs); segments per
// job and the pool mode knobs are read per job by the adapters.
func applySettings(q *queue.Manager, pool *proxypool.Pool, log *slog.Logger) func(old, cur settings.Values) {
	return func(_, cur settings.Values) {
		q.SetLimits(cur.Jobs, cur.PerHost)
		media.SetBandwidthLimit(cur.BandwidthKiB)
		if pool != nil {
			pool.SetLive(poolLive(cur))
		}
		log.Info("settings applied", "jobs", cur.Jobs, "perHost", cur.PerHost, "segments", cur.Segments,
			"bandwidthKiB", cur.BandwidthKiB, "pool", cur.PoolEnabled, "poolDefault", cur.PoolDefault, "direct", cur.PoolDirect)
	}
}

// parsePrefixes accepts CIDRs and bare addresses.
func parsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR or address", s)
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}
