# hls-hydra

A self-hosted video download server, like Video DownloadHelper but running on your server. A userscript in your browser sends the page you are looking at; the server works out where the video really is, downloads it (HLS, DASH or a plain file, muxed with ffmpeg) and files it into a mounted media library by rules you write.

It is a Go rewrite (`github.com/Battleroid/hls-hydra`, binary `hydra`).

> **Status:** under construction. The userscript, the container image and the deployment in this repository are done; the server packages are being built in parallel. Sections below say which parts describe server behaviour that may not be wired up yet.

## Why

Browser-side downloaders break on the same things, again and again. hydra does the download on the server, where it can retry properly:

- **Referer-gated CDNs.** The userscript sends the page URL, user agent and cookies with the job, and hydra replays the page as the `Referer` for every manifest, segment and key request.
- **Signed, expiring URLs.** A retry does not reuse a dead URL: the job keeps the page, so the media URL is resolved again from scratch.
- **Pages with decoys.** Thumbnails like `/x.mp4/x.mp4-9.jpg` are not media; the userscript matches extensions on the URL path only, and the server verifies candidates before choosing one.

## Features

- One-click or `Alt+Shift+D` from any page, or a button over any `<video>` at least 200 px wide.
- HLS, DASH and progressive downloads; ffmpeg muxing; `yt-dlp` and an optional headless-Chrome sidecar as fallbacks for hard pages.
- Rule file that routes each download into a folder structure, with a per-site proxy, quality cap and overwrite policy.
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
| `Alt+Shift+D` | Same. |
| **Hydra** button over a video | Sends the page with that video's sources first. |

All requests use `GM_xmlhttpRequest`, so the server needs no CORS headers. After sending, a toast shows `Queued` with the destination path; click it to open the job page.

## API

Authenticate with `Authorization: Bearer <token>`.

| Request | Response |
|---|---|
| `POST /api/v1/jobs` | `202 {"id","status","rule","destPath"}`; errors are `{"error": "..."}` with 400, 401, 429 or 5xx. |
| `GET /api/v1/jobs/{id}` | The job: status, progress, resolved media, destination. |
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

Every rendered path is sanitised and kept inside the library root. See [`deploy/rules.example.yaml`](deploy/rules.example.yaml) for a commented starting point. *(The rule engine is a separate package that is still being integrated; the file format may change before the first release.)*

## Development

Nothing is installed on the host: tests and tools run in pinned containers through the Makefile. On Windows, run `make` from WSL with Docker available.

```sh
make help       # list targets
make test       # go vet + go test -race, then the userscript tests (node --test)
make test-js    # only test/js
make lint       # golangci-lint
make image      # build the runtime image as hls-hydra:dev
```

```sh
# from PowerShell
wsl -d Ubuntu -- bash -lc 'cd /mnt/c/path/to/hls-hydra && make test'
```

The userscript is plain JavaScript with its logic (URL classification, collection, request building, settings defaults) in functions that `test/js/userscript.test.mjs` loads in Node by setting `globalThis.__HYDRA_TEST__` before evaluating the file.

### Image

The runtime image is Alpine with `ffmpeg` and `yt-dlp`. yt-dlp is the official standalone `yt-dlp_musllinux` (or `_aarch64`) build, pinned by version and SHA-256 in the `Dockerfile`: Alpine's own package trails the releases, and extractors break often enough that a fresh pin matters. To bump it, change `YTDLP_VERSION` and both hashes from the release's `SHA2-256SUMS`.

Releases are built by `.github/workflows/release.yml` on `v*` tags for `linux/amd64` and `linux/arm64` and pushed to `ghcr.io/battleroid/hls-hydra`.
