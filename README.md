# hydra

A self-hosted video download server, like Video DownloadHelper but running on your server. A userscript in your browser sends the page you are looking at; the server works out where the video really is, downloads it (HLS, DASH or a plain file, muxed with ffmpeg) and files it into a mounted media library by rules you write.

It is a Go rewrite (`github.com/Battleroid/hydra`, binary `hydra`).

> **Status:** under construction. The userscript, the container image and the deployment in this repository are done; the server packages are being built in parallel. Sections below say which parts describe server behaviour that may not be wired up yet.

## Why

Browser-side downloaders break on the same things, again and again. hydra does the download on the server, where it can retry properly:

- **Referer-gated CDNs.** The userscript sends the page URL, user agent and cookies with the job, and hydra replays the page as the `Referer` for every manifest, segment and key request.
- **Signed, expiring URLs.** A retry does not reuse a dead URL: the job keeps the page, so the media URL is resolved again from scratch.
- **Pages with decoys.** Thumbnails like `/x.mp4/x.mp4-9.jpg` are not media; the userscript matches extensions on the URL path only, and the server verifies candidates before choosing one.

## Features

- One click or a hotkey (default `Alt+Shift+D`, change it in the script's settings) from any page, or a button over any `<video>` at least 200 px wide.
- HLS, DASH and progressive downloads; ffmpeg muxing; `yt-dlp` and an optional headless-Chrome sidecar as fallbacks for hard pages.
- Rule file that routes each download into a folder structure, with a per-site proxy, quality cap and overwrite policy.
- A proxy pool (free lists, a paste box, `proxies.txt`) that can carry a whole job through one proxy or spread its pieces over many.
- Web UI with live progress, a job queue with retries, and a rule tester. *(Server work in progress.)*
- Small image (Alpine, `ffmpeg`, a pinned `yt-dlp`), non-root, read-only root filesystem.

## Architecture

```
 browser                                  your server (docker compose)
┌──────────────┐  HTTPS   ┌───────┐      ┌────────────────────────────────────────────────┐
│ userscript   │─────────▶│ Caddy │─────▶│ hydra                                          │
│ GM_xhr       │ POST     │ TLS   │ :8080│                                                │
│ page URL,    │ /api/v1/ └───────┘      │  extract chain (first success wins):           │
│ media hints, │ jobs                    │   hints → site resolvers → static HTML         │
│ UA, cookies  │                         │        → headless browser → yt-dlp            │
└──────────────┘                         │                │                               │
                                         │                ▼                               │
                                         │  router (rules.yaml) → downloader → library    │
                                         │   picks the folder    HLS/DASH/file   /downloads│
                                         │   and file name       + ffmpeg mux             │
                                         └────────────────────────────────────────────────┘
                                                          optional: chrome sidecar (profile "browser")
```

1. The userscript posts the page URL, a title, any media URLs it saw, and the browser's headers.
2. Extraction tries the cheap options first: the hints from the browser, per-site resolvers, the page's static HTML, a headless browser, and finally `yt-dlp`. The result records which candidates were tried and why one won.
3. The router matches the rules against the page URL and renders the destination path.
4. The downloader fetches the segments (or the file) with the headers that were proven to work, and ffmpeg muxes them into the library.

## Quick start

```sh
cd deploy
cp .env.example .env     # set HYDRA_DOMAIN, HYDRA_ADMIN_PASSWORD, HYDRA_SESSION_KEY, HYDRA_API_TOKENS
docker compose up -d
```

Full walkthrough, including TLS for a LAN (the userscript needs a certificate your browser trusts), mounting an existing media folder and the optional Chrome sidecar: [deploy/README.md](deploy/README.md).

## Userscript

Install [Violentmonkey](https://violentmonkey.github.io/) (or Tampermonkey), then open

```
https://<your-domain>/userscript/hydra.user.js
```

The server fills in its own URL. Open the Violentmonkey menu on any page, choose **Hydra settings**, and paste an API token from `HYDRA_API_TOKENS`.

| Trigger | What it does |
|---|---|
| Menu: **Send page to Hydra** | Sends the page with every `<video>` and media URL it saw. |
| Hotkey (default `Alt+Shift+D`) | Same. Record a different combo, or none, in the script's settings dialog. |
| **Hydra** button over a video | Sends the page with that video's sources first. |

All requests use `GM_xmlhttpRequest`, so the server needs no CORS headers. After sending, a toast shows `Queued` with the destination path; click it to open the job page.

## API

Authenticate with `Authorization: Bearer <token>`.

| Request | Response |
|---|---|
| `POST /api/v1/jobs` | `202 {"id","status","rule","destPath"}`; errors are `{"error": "..."}` with 400, 401, 429 or 5xx. |
| `GET /api/v1/jobs/{id}` | The job: status, progress, resolved media, destination. |
| `GET /api/v1/proxies` | Pool stats and every proxy (no credentials). `POST` adds `{"text": "..."}`, `DELETE /api/v1/proxies/{id}` removes one, `POST /api/v1/proxies/{id}/{check,disable,enable}`, `POST /api/v1/proxies:check`, and `GET`, `POST` and `DELETE /api/v1/proxies/sources` manage the lists. |
| `GET /healthz` | `200` when the server is up. |

The body of `POST /api/v1/jobs`:

```json
{
  "pageUrl": "https://site.example/watch/123",
  "title": "Optional title",
  "media": [{ "url": "https://cdn.example/master.m3u8", "kind": "hls" }],
  "headers": { "referer": "https://site.example/watch/123", "userAgent": "...", "cookie": "..." },
  "vars": { "show": "extra values for rule templates" },
  "dest": "optional/folder",
  "filename": "optional name without extension",
  "quality": { "maxHeight": 1080 }
}
```

Only `pageUrl` is required. `kind` is `hls`, `dash` or `direct`; hints are candidates, not trusted. The Go types are in [`internal/core/types.go`](internal/core/types.go).

## Rules

`config/rules.yaml` decides where each download goes. A rule matches on the page's host, path, URL or title and renders a destination under the library root from a Go template; the first match wins. A rule can also set a proxy, a quality cap and an overwrite policy.

```yaml
root: /downloads
defaults: { overwrite: rename }
rules:
  - name: lectures
    match: { host: lectures.example.edu }
    dest: 'Lectures/{{ .title | slug }}.{{ .ext }}'
    quality: { maxHeight: 720 }
  - name: default
    dest: '{{ .host }}/{{ now | date "2006-01" }}/{{ .title | default .id | trunc 120 }}.{{ .ext }}'
```

Every rendered path is sanitised and kept inside the library root. See [`deploy/rules.example.yaml`](deploy/rules.example.yaml) for a commented starting point.

## Proxy pool

hydra can spread downloads over many proxies, typically free public ones. It is off until you add proxies and a rule (or `HYDRA_POOL_DEFAULT`) asks for it.

**Where proxies come from.** These can be combined:

- **Free lists.** URLs fetched every 30 minutes, set in `HYDRA_POOL_SOURCES` or added on the **Proxies** page. Each line is `ip:port` or `scheme://[user:pass@]host:port`.
  - Prefix a URL with a scheme (`socks5=https://…`) to say what its bare lines are. Otherwise a path containing `socks5` means SOCKS5, a file name containing `http` means HTTP, and anything else is detected on the first check.
  - Lists are capped at 4 MiB. Only public IP addresses are accepted from them, so a list cannot point hydra at your own network.
- **The Proxies page.** Paste one proxy per line.
- **`/config/proxies.txt`.** One proxy per line. It is reloaded when it changes, and lines removed from it leave the pool.

**Health.** A bounded checker (32 checks at once) fetches `HYDRA_POOL_CHECK_URL` through every proxy, by default `https://www.gstatic.com/generate_204`. That is Google's connectivity-check endpoint: HTTPS on a global anycast front, an empty 204 response, no cookies, and stable for over a decade.
- The fetch runs through a CONNECT (or SOCKS) tunnel with certificate verification, so a proxy that cannot tunnel, intercepts TLS or rewrites the answer fails.
- Healthy proxies are re-checked every `HYDRA_POOL_CHECK_INTERVAL`.

**Scoring.**
- Real download outcomes, bytes per second and errors, feed the same score as the health checks. The score is a Wilson lower bound on the success rate, weighted by latency and throughput, and the counts halve every 6 hours.
- A failure that is the proxy's fault puts it in a cooldown that doubles with each failure in a row: from 20 s, from 1 min for 429, up to 1 h. That covers no connection, a broken or altered body, 403, 407, 429 and 5xx.
- Five failures in a row mark a proxy dead. Dead proxies from lists are evicted after 6 hours.
- A site's own errors, such as 404, do not count against a proxy.

**Runtime settings.** The settings page has a **Downloads** section (jobs at once, jobs per site, segments per job, a bandwidth cap in KiB/s; from `HYDRA_CONCURRENCY`, `HYDRA_PER_HOST`, `HYDRA_SEGMENT_CONCURRENCY` and `HYDRA_BANDWIDTH`, default 3, 2, 8 and 0 for unlimited) and a **Proxy pool** section (the pool's on/off switch, default mode, direct connection, spread width, pieces per proxy, check interval, size cap). The environment variables give the defaults; a value saved on the page (or with `PUT /api/v1/settings`) wins over the environment, survives restarts, and applies at once. Each field shows where its value comes from (default, env or saved) and has a reset that drops the saved value. Raising a limit starts waiting jobs straight away; lowering one stops nothing, it only holds new jobs until enough finish. Segments per job, spread width and pieces per proxy apply to jobs that start after the change. `GET /api/v1/settings` lists every setting; `PUT` takes `{"values": {"jobs.perHost": 4, "pool.enabled": false}, "reset": ["pool.max"]}`, all or nothing. With the pool switched off, every job goes direct whatever its `pool:` rule says (one log line per job), and list fetches and health checks pause. `HYDRA_POOL=off` starts no pool at all: rules that ask for one go direct, and the Proxies page and the pool settings are hidden.

**Direct connection** (`HYDRA_POOL_DIRECT`, the setting, or a rule's `direct:` key): may a pool job use the job's own route, which is direct, or the rule's `proxy:` or `HYDRA_PROXY` when set?
- `never`: proxies only; a job fails when they do (the behaviour before v0.3).
- `fallback` (default): in spread, a piece the proxies cannot carry (no healthy proxy to lease within the lease wait, or the piece's tries used up) goes direct instead of failing the attempt, logged once per job. A spread or single job with nothing to lease at the start runs direct. In single, when the leased proxy dies and nothing replaces it, the job resolves the page again directly (the link may be tied to the proxy's address) and resumes: the parts and segments already finished are kept.
- `mix`: in spread, the direct connection is one more carrier next to the proxies, with up to the per-proxy number of pieces in flight; like any carrier it takes the next piece as soon as it is free, so a fast link carries more. In single it behaves like `fallback`.

Direct pieces feed no proxy score; the job log says how many pieces and bytes the direct connection carried. Under the default `fallback`, a pool rule that used to fail when its proxies did now finishes from this server's own address; set `never` (globally or on the rule) where that matters. An IP-bound link in spread still falls back to `single` through one proxy, also in `mix`.

**Rule key `pool:`** is `off`, `single` or `spread`. A rule without it gets `HYDRA_POOL_DEFAULT` (default `off`). Setting both `proxy:` and `pool: single|spread` on one rule is a validation error.

| Mode | What happens |
|---|---|
| `single` | One healthy proxy is leased for the job, and **both the resolve and the download** go through it, because signed links are often tied to the IP that fetched the page. Segment concurrency is held to `HYDRA_POOL_PER_PROXY`. |
| `spread` | The resolve goes direct, or through `HYDRA_PROXY`. Then `HYDRA_POOL_SPREAD` proxies are leased, and the download's pieces are spread over them, with at most `HYDRA_POOL_PER_PROXY` in flight on each. Pieces are 4–16 MiB byte ranges of a file, or HLS/DASH segments. A failed piece is retried on a different proxy, and a range resumes where it stopped. A piece keeps going while the pool can supply fresh proxies, up to 30 counted tries; tries through proxies that could not be reached or that intercept TLS are free. If an attempt still fails, the finished parts (and, for HLS/DASH, the segments already written) stay in the work folder, and the next attempt continues from them. Cancel and delete remove the folder; otherwise the stale sweep removes it after 24 h. A proxy that fails 3 times in a row is dropped from the job and replaced from the pool. A file whose server does not support ranges goes through one proxy at a time. |

If `HYDRA_POOL_DEFAULT` is `single`, a rule with its own `proxy:` keeps that proxy. If the default is `spread`, such a rule resolves through its proxy and spreads only the pieces.

**IP-bound links.** In spread mode, a piece may get 401 or 403 through two pool proxies before any piece of the job has got through, even though the job's own route has just fetched the manifest or size probe. It then marks the link as IP-bound and falls back to `single`: it resolves again and downloads through one proxy, within the same attempt. The job log says so, and that host starts in `single` for the next 6 hours. A 401 or 403 through a proxy is judged per piece. If another proxy then fetches the piece, the refusing proxy is charged. If a second proxy refuses it after other pieces got through, the link has expired: the queue resolves it again, and no proxy is charged.

**Hostile proxies.** Free proxies are treated as hostile. In both modes, the download's pieces (ranges and segments) go through these checks:
- HTTPS goes through CONNECT tunnels, so TLS is end to end. Pieces only carry Cookie and Authorization over HTTPS, to the media URL's own domain.
- Every range answer must be a 206 with exactly the Content-Range that was asked for. Plain-HTTP pieces that start a file or segment must start with a media signature.
- A piece try that receives nothing for 30 s is abandoned and retried.
- A certificate that fails to verify through a proxy, on a host that verified through the job's own route or another proxy, means the proxy intercepts TLS. The proxy is marked dead at once with "TLS interception" and left out of scheduled checks; only a manual re-check clears it.

In `single` mode, the page fetch, the manifests and keys also go through the proxy, with the cookies the page needs. Use it only for sites where that is acceptable, or where the media is HTTPS. A proxy with a password does not work with the headless-Chrome stage, and yt-dlp receives the proxy password on its command line inside the container.
- Proxy passwords never appear in job logs, the UI or the API. They are stored in the database, like `HYDRA_PROXY` is in the environment.
- Leases are exclusive: a proxy serves one job at a time, so the per-proxy cap holds across jobs. They are released when the attempt ends, including on cancel.

The **Proxies** page (`/proxies`) shows:
- tiles for total, healthy, cooling, dead and in use;
- the lists with their last fetch result and proxy count;
- the paste box;
- a table you can filter and sort, with re-check, disable and delete per proxy, plus "check all now".

The same is available as JSON under `/api/v1/proxies`.

| Variable | Default | |
|---|---|---|
| `HYDRA_POOL` | `on` | `off` starts no pool at all and hides the Proxies page and the pool settings. |
| `HYDRA_POOL_DEFAULT` | `off` | Mode for rules without `pool:` (`off`, `single`, `spread`). |
| `HYDRA_POOL_DIRECT` | `fallback` | Direct connection for pool jobs: `never`, `fallback` or `mix`. |
| `HYDRA_POOL_SOURCES` | none | Comma-separated free-list URLs, optionally `scheme=URL`. |
| `HYDRA_POOL_CHECK_URL` | `https://www.gstatic.com/generate_204` | HTTPS target of the health check. |
| `HYDRA_POOL_CHECK_INTERVAL` | `10m` | How often healthy proxies are re-checked (30s–24h). |
| `HYDRA_POOL_MAX` | `2000` | Pool size cap. |
| `HYDRA_POOL_SPREAD` | `8` | Proxies leased per spread job. |
| `HYDRA_POOL_PER_PROXY` | `2` | Pieces in flight per proxy. |


## Development

Nothing is installed on the host: tests and tools run in pinned containers through the Makefile. On Windows, run `make` from WSL with Docker available.

```sh
make help       # list targets
make test       # go vet + go test -race, then the userscript tests (node --test)
make test-js    # only test/js
make lint       # golangci-lint
make image      # build the runtime image as hydra:dev
```

```sh
# from PowerShell
wsl -d Ubuntu -- bash -lc 'cd /mnt/c/path/to/hydra && make test'
```

The userscript is plain JavaScript with its logic (URL classification, collection, request building, settings defaults) in functions that `test/js/userscript.test.mjs` loads in Node by setting `globalThis.__HYDRA_TEST__` before evaluating the file.

### Image

The runtime image is Alpine with `ffmpeg` and `yt-dlp`. yt-dlp is the official standalone `yt-dlp_musllinux` (or `_aarch64`) build, pinned by version and SHA-256 in the `Dockerfile`: Alpine's own package trails the releases, and extractors break often enough that a fresh pin matters. To bump it, change `YTDLP_VERSION` and both hashes from the release's `SHA2-256SUMS`.

Releases are automated with release-please; see [Releases](#releases).

## Releases

Releases come from [release-please](https://github.com/googleapis/release-please) and Conventional Commits:

1. Every push to `main` updates a "chore: release X.Y.Z" pull request. It holds the version bump, `CHANGELOG.md` and `.release-please-manifest.json`. Before 1.0, `feat:` bumps the minor version, and `fix:`, `perf:`, `security:` and `deps:` bump the patch version.
2. Merging that pull request tags `vX.Y.Z` and publishes a GitHub release with the changelog entry. The same workflow then runs the tests and pushes `ghcr.io/battleroid/hydra:{X.Y.Z, X.Y, latest}` for `linux/amd64` and `linux/arm64`.

PR titles must be Conventional Commits (`feat(extract): …`, `fix(proxies): …`), because pull requests are squash-merged and release-please reads the titles. Dependabot proposes dependency updates weekly as `deps(…)` PRs, and govulncheck runs on every PR and weekly.
