# Writing Site Plugins

Site plugins let you define custom extraction logic for a specific site without touching any core code. A plugin runs **before** the generic pipeline layers, so if your plugin matches the URL it gets full control.

## When to write a plugin

The generic pipeline (yt-dlp → Playwright → streamlink) handles most sites automatically. Write a plugin when:

- A site requires a login session or specific cookies
- The stream URL is constructed from a non-obvious API call (e.g. fetching a token first)
- The site uses a non-standard player that the generic layers can't detect
- You want deterministic, fast extraction without spinning up a browser

## How it works

On startup, Hydra scans `src/hls_hydra/extractor/plugins/` (and optionally `HYDRA_PLUGINS_DIR`) for Python files. Any class that subclasses `SitePlugin` with a non-empty `HANDLES` list is registered automatically — no imports or configuration needed.

When a job is submitted, the URL's hostname is matched against every registered plugin's `HANDLES` patterns (using `fnmatch`, so wildcards work). The first match wins and its `extract()` method is called instead of the generic pipeline.

## Minimal example

```python
# src/hls_hydra/extractor/plugins/mysite.py
from hls_hydra.extractor.plugins.base_plugin import SitePlugin
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext, StreamFormat
import httpx


class MySitePlugin(SitePlugin):
    HANDLES = ["mysite.com", "www.mysite.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        # Parse the video ID from the page URL
        video_id = url.rstrip("/").split("/")[-1]

        # Call the site's API to get the stream URL
        async with httpx.AsyncClient() as client:
            resp = await client.get(
                f"https://api.mysite.com/v2/videos/{video_id}",
                headers={"Referer": url},
            )
            resp.raise_for_status()
            data = resp.json()

        stream_url = data["hls_url"]
        return ExtractionResult(
            stream_url=stream_url,
            stream_format=StreamFormat.HLS,
        )
```

Drop this file in `src/hls_hydra/extractor/plugins/` and restart Hydra. No other changes needed.

## Using an external directory

If you don't want to modify the installed package, set `HYDRA_PLUGINS_DIR` to a directory containing your plugin files:

```bash
HYDRA_PLUGINS_DIR=/home/me/my-hydra-plugins python -m hls_hydra
```

Or in `.env`:
```
HYDRA_PLUGINS_DIR=/home/me/my-hydra-plugins
```

Hydra loads all `.py` files from that directory at startup.

## The `ExtractionContext` object

The `ctx` argument passed to `extract()` carries shared state:

```python
@dataclasses.dataclass
class ExtractionContext:
    page_url: str                    # the original URL submitted by the user
    config: dict                     # per-job config from the API request body
    browser_cookies: list[dict]      # cookies captured by earlier Playwright layers (if any)
    user_agent: str                  # browser user-agent string
```

## The `ExtractionResult` object

Your plugin must return an `ExtractionResult`:

```python
@dataclasses.dataclass
class ExtractionResult:
    stream_url: str               # REQUIRED — the m3u8, mpd, or direct video URL
    stream_format: StreamFormat   # HLS, DASH, MP4, or UNKNOWN
    segments: list[SegmentInfo]   # optional — pre-parsed segment list (skips parsing step)
    headers: dict[str, str]       # headers to send on every segment request
    cookies: dict[str, str]       # cookies to send on every segment request
    drm: DRMInfo                  # set drm.detected=True to flag DRM and abort
    layer_used: int               # set automatically by the pipeline
    extractor_name: str           # set automatically
    metadata: dict                # anything you want to store (title, duration, etc.)
```

### Passing auth headers to the downloader

If the stream requires session tokens or signed URLs, include them in `headers`:

```python
return ExtractionResult(
    stream_url=stream_url,
    stream_format=StreamFormat.HLS,
    headers={
        "Authorization": f"Bearer {token}",
        "Referer": url,
        "Origin": "https://mysite.com",
    },
)
```

These headers are forwarded on every `.ts` segment request.

### Passing cookies

```python
return ExtractionResult(
    stream_url=stream_url,
    cookies={"session": session_cookie, "token": auth_token},
)
```

### Pre-parsed segments (skip the M3U8 fetching step)

If you already know all the segment URLs, include them to skip the playlist-fetching step entirely:

```python
from hls_hydra.extractor.models import SegmentInfo

segments = [
    SegmentInfo(index=i, url=f"https://cdn.mysite.com/seg{i:04d}.ts", duration=2.0)
    for i in range(total)
]
return ExtractionResult(stream_url=segments[0].url, segments=segments)
```

### Flagging DRM

If you detect DRM, return a result with `drm.detected = True`. The job will be marked as DRM-protected and no download will be attempted:

```python
from hls_hydra.extractor.models import DRMInfo

return ExtractionResult(
    stream_url=stream_url,
    drm=DRMInfo(detected=True, scheme="widevine"),
)
```

## Patterns for common site types

### Site with a JSON API (most common)

```python
class ApiSitePlugin(SitePlugin):
    HANDLES = ["videos.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        video_id = url.split("/watch/")[1].split("?")[0]
        async with httpx.AsyncClient(headers={"Referer": url}) as client:
            resp = await client.get(f"https://videos.example.com/api/stream/{video_id}")
            data = resp.json()
        return ExtractionResult(
            stream_url=data["sources"]["hls"],
            stream_format=StreamFormat.HLS,
            metadata={"title": data.get("title"), "duration": data.get("duration")},
        )
```

### Site that requires a login cookie

```python
class AuthSitePlugin(SitePlugin):
    HANDLES = ["members.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        import os
        session_cookie = os.environ["EXAMPLE_SESSION_COOKIE"]

        async with httpx.AsyncClient(
            cookies={"session": session_cookie},
            headers={"Referer": url},
        ) as client:
            # Fetch the page and find the stream URL in the HTML
            page = await client.get(url)
            import re
            match = re.search(r'"hls_url"\s*:\s*"([^"]+)"', page.text)
            if not match:
                return None  # fall through to generic pipeline
            return ExtractionResult(
                stream_url=match.group(1),
                stream_format=StreamFormat.HLS,
                cookies={"session": session_cookie},
            )
```

Returning `None` from `extract()` tells Hydra to fall through to the generic pipeline layers.

### Site that builds a signed URL from multiple requests

```python
class TokenSitePlugin(SitePlugin):
    HANDLES = ["stream.example.com", "*.stream.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        video_id = url.split("/v/")[1]
        async with httpx.AsyncClient() as client:
            # Step 1: get a short-lived token
            token_resp = await client.post(
                "https://stream.example.com/auth/token",
                json={"video_id": video_id},
                headers={"Referer": url},
            )
            token = token_resp.json()["token"]

            # Step 2: build the signed m3u8 URL
            stream_url = f"https://cdn.stream.example.com/{video_id}/index.m3u8?token={token}"

        return ExtractionResult(
            stream_url=stream_url,
            stream_format=StreamFormat.HLS,
            headers={"Referer": url},
        )
```

### Site requiring a Playwright browser session

If you need a real browser (JavaScript-rendered page, login form, etc.), use Playwright directly:

```python
class BrowserSitePlugin(SitePlugin):
    HANDLES = ["app.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        try:
            from playwright.async_api import async_playwright
        except ImportError:
            return None  # fall through

        found_url = None

        async with async_playwright() as pw:
            browser = await pw.chromium.launch(headless=True)
            context = await browser.new_context()

            async def on_response(response):
                nonlocal found_url
                if ".m3u8" in response.url:
                    found_url = response.url

            context.on("response", on_response)
            page = await context.new_page()
            await page.goto(url, wait_until="networkidle", timeout=15000)

            # Click play if needed
            try:
                await page.click('[aria-label*="play" i]', timeout=2000)
                await page.wait_for_timeout(3000)
            except Exception:
                pass

            cookies = {c["name"]: c["value"] for c in await context.cookies()}
            await browser.close()

        if not found_url:
            return None

        return ExtractionResult(
            stream_url=found_url,
            stream_format=StreamFormat.HLS,
            cookies=cookies,
            headers={
                "Referer": url,
                "User-Agent": ctx.user_agent,
            },
        )
```

## Hostname patterns

`HANDLES` supports `fnmatch` wildcards:

| Pattern | Matches |
|---|---|
| `"example.com"` | `example.com` only |
| `"www.example.com"` | `www.example.com` only |
| `"*.example.com"` | `cdn.example.com`, `stream.example.com` — **not** `example.com` |
| `"*.example.com", "example.com"` | Both the root and all subdomains |

## Testing your plugin

Write a unit test that mocks the HTTP calls:

```python
# tests/unit/test_mysite_plugin.py
import pytest
import respx
import httpx
from hls_hydra.extractor.models import ExtractionContext
from hls_hydra.extractor.plugins.mysite import MySitePlugin


@respx.mock
async def test_mysite_extracts_stream():
    respx.get("https://api.mysite.com/v2/videos/abc123").mock(
        return_value=httpx.Response(200, json={"hls_url": "https://cdn.mysite.com/stream.m3u8"})
    )

    plugin = MySitePlugin()
    ctx = ExtractionContext(page_url="https://mysite.com/watch/abc123")
    result = await plugin.extract("https://mysite.com/watch/abc123", ctx)

    assert result is not None
    assert result.stream_url == "https://cdn.mysite.com/stream.m3u8"
```

Run with:
```bash
python -m pytest tests/unit/test_mysite_plugin.py -v
```
