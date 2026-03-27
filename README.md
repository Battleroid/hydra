# HLS Hydra

A one-stop shop for ripping non-DRM video from any page URL. Submit a video page URL — Hydra finds the embedded stream, downloads it in parallel, and assembles the output file. No need to know the stream URL.

## Features

- **Site-agnostic extraction** — submit any page URL, not a stream URL
- **7-layer detection pipeline** — static scrape → Playwright CDP → JS hook → mitmproxy → yt-dlp → streamlink/ffprobe → DRM detection
- **Site-specific plugins** — drop a `.py` file to handle sites that need custom logic
- **Parallel segment download** with resume-on-crash (stale segments reset at startup)
- **Proxy pool** with health scoring and cloud spawning (DigitalOcean, AWS, GCP, Fly.io)
- **REST API + WebSocket** for real-time progress events
- **Web dashboard** — dark-theme SPA, no external dependencies
- **Docker-ready** — `docker compose up` and go

## Quick Start

### Docker (recommended)

```bash
cp .env.example .env
docker compose up
```

Open `http://localhost:8000`, paste a video page URL, click **Rip**.

### Local

```bash
pip install -e ".[dev]"
playwright install chromium
cp .env.example .env
mkdir -p data/jobs
alembic upgrade head
python -m hls_hydra
```

## Usage

Submit any URL that has a video player embedded — a watch page, a news article with a video, a sports stream page. Hydra will find the stream for you.

```bash
# Via API
curl -X POST http://localhost:8000/api/v1/jobs \
  -H "Content-Type: application/json" \
  -d '{"url": "https://example.com/watch/some-video"}'

# Then start it
curl -X POST http://localhost:8000/api/v1/jobs/{id}/start
```

Output files land in `data/jobs/{job_id}/output.mp4`.

## Configuration

All settings are environment variables (or `.env` file):

| Variable | Default | Description |
|---|---|---|
| `DATABASE_URL` | `sqlite+aiosqlite:///./data/hydra.db` | SQLAlchemy async DB URL |
| `MAX_CONCURRENT_SEGMENTS` | `8` | Parallel segment downloads per job |
| `SEGMENT_TIMEOUT_SECONDS` | `30` | Per-segment download timeout |
| `MAX_RETRIES_PER_SEGMENT` | `5` | Retries before marking a segment failed |
| `OUTPUT_DIR` | `./data/jobs` | Where assembled files are saved |
| `PROXY_HEALTH_CHECK_INTERVAL` | `60` | Seconds between proxy health checks |
| `PROXY_MAX_FAILURES` | `3` | Failures before a proxy is deactivated |
| `API_HOST` | `0.0.0.0` | Bind address |
| `API_PORT` | `8000` | Listen port |
| `HYDRA_PLUGINS_DIR` | _(unset)_ | External plugin directory (see below) |

### Cloud provider credentials (all optional)

| Variable | Provider |
|---|---|
| `DO_API_TOKEN` | DigitalOcean |
| `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / `AWS_REGION` | AWS |
| `GCP_PROJECT_ID` | GCP (uses Application Default Credentials) |
| `FLYIO_API_TOKEN` / `FLYIO_APP_NAME` | Fly.io |

## REST API

| Method | Path | Description |
|---|---|---|
| `POST` | `/api/v1/jobs` | Create a job (`{"url": "..."}`) |
| `GET` | `/api/v1/jobs` | List all jobs |
| `GET` | `/api/v1/jobs/{id}` | Get job detail |
| `POST` | `/api/v1/jobs/{id}/start` | Start or resume a job |
| `POST` | `/api/v1/jobs/{id}/pause` | Pause a running job |
| `DELETE` | `/api/v1/jobs/{id}` | Cancel a job |
| `GET` | `/api/v1/jobs/{id}/segments` | Segment-level status |
| `GET` | `/api/v1/proxies` | List proxy pool |
| `POST` | `/api/v1/proxies` | Add a proxy manually |
| `POST` | `/api/v1/proxies/spawn` | Spawn cloud proxies |
| `GET` | `/api/v1/system/health` | Liveness check |
| `WS` | `/ws/events` | Real-time event stream |

### WebSocket events

```json
{"type": "job_status",    "job_id": "...", "status": "running",  "ts": "..."}
{"type": "segment_done",  "job_id": "...", "data": {"index": 4, "total": 120, "pct": 3.3, "bytes": 204800}, "ts": "..."}
{"type": "segment_failed","job_id": "...", "data": {"index": 7, "error": "..."}, "ts": "..."}
{"type": "proxy_health",  "proxy_id": "...", "data": {"health": 0.91, "active": true}, "ts": "..."}
```

## Proxy Pool

Hydra can use a pool of HTTP proxies to distribute segment downloads across multiple IPs — useful for rate-limited sources.

### Add proxies manually

```bash
curl -X POST http://localhost:8000/api/v1/proxies \
  -H "Content-Type: application/json" \
  -d '{"ip": "1.2.3.4", "port": 3128}'
```

### Spawn cloud proxies

```bash
# Spin up 3 DigitalOcean droplets as proxies
curl -X POST http://localhost:8000/api/v1/proxies/spawn \
  -H "Content-Type: application/json" \
  -d '{"provider": "digitalocean", "count": 3, "region": "nyc3"}'
```

Supported providers: `digitalocean`, `aws`, `gcp`, `flyio`.

Each spawned instance runs `3proxy` on port 3128, installed via cloud-init.

## Development

```bash
make dev          # install + playwright chromium
make test         # unit + integration
make test-unit    # unit only
make lint         # ruff
make typecheck    # mypy
make migrate      # alembic upgrade head
```

## Testing

```
tests/
├── unit/         # isolated, no I/O (fast)
└── integration/  # aiohttp mock server + in-memory SQLite
```

```bash
python -m pytest tests/ -v
```

100 tests, ~2 seconds.

## Writing Site Plugins

See [PLUGINS.md](PLUGINS.md) for the complete guide on writing custom extractors for specific sites.
