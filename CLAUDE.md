# CLAUDE.md

hydra is a self-hosted video download server. A userscript (or the API) sends a page URL. The server:
1. extracts and verifies the media;
2. downloads it (HLS, DASH or a direct file, muxed with ffmpeg), optionally over a pool of proxies;
3. files it into a mounted library by YAML rules.

## Layout

- **`cmd/hydra`:** the server and its CLI (`serve`, `healthcheck`, `rules test`, `token create`). `wire.go` and `pool.go` adapt the packages to each other.
- **`internal/core`:** the shared types.
- **`internal/web/service.go`:** the interfaces between the web layer and the rest. Keep both of these stable.
- **`internal/extract`:** the resolver chain and candidate validation.
- **`internal/media`:** the downloader.
- **`internal/router`:** the rules.
- **`internal/library`:** the sandboxed library.
- **`internal/queue`:** scheduling.
- **`internal/proxypool`:** the free-proxy pool.
- **`internal/settings`:** live settings.
- **`internal/store`:** SQLite, with numbered migrations in `internal/store/migrations`.
- **`internal/testsite`:** a fake site that reproduces real-world gates (Referer-gated redirects, decoys, expiring signed links, thumbnail look-alikes). Tests use it, never the internet.
- **`internal/web`:** html/template + htmx + ES modules on the vendored Patchbay kit (`static/vendor/patchbay`, hash-pinned).
- **`clients/userscript`:** the Violentmonkey/Tampermonkey script. It uses `GM_xmlhttpRequest` only.
- **`deploy/`:** the compose stack (hydra, Caddy, an optional headless Chrome) and `rules.example.yaml`.

## Commands

Everything runs in pinned containers (on Windows, from WSL Ubuntu with Docker Desktop).

```sh
make test            # go vet + go test -race, then the userscript's node tests
make lint            # golangci-lint
make image           # the runtime image hydra:dev
```

## Rules

- **Never name a real site** in code, tests, docs, commits or PRs. The sample site is `example.com`. testsite reproduces site behaviour under generic names.
- **Conventional Commits.** PRs are squash-merged, and pr-title.yml checks that the title is a Conventional Commit, because release-please builds the changelog from them. Types: `feat`, `fix`, `perf`, `security`, `deps`, `docs`, `refactor`, `test`, `ci`, `build`, `chore`.
- **Releases:**
  - Merging release-please's "chore: release X.Y.Z" PR tags the release and publishes `ghcr.io/battleroid/hydra:{X.Y.Z, X.Y, latest}`.
  - Don't push version tags by hand.
- **No inline styles, scripts or handlers** in templates. The CSP forbids them, and a test checks it.
- **Every route declares its access level.** API errors are JSON.
- **Example rules:** `deploy/rules.example.yaml` never ships an active `proxy:` or `pool:` line, because a test enforces it. A proxy that isn't running fails every fetch.
- **Proxy pool:** a ban for TLS interception (lastErr starts with `TLS interception`) is lifted only by a re-check by name. Nothing else may lift it: not late piece successes, not "check all", not eviction.
