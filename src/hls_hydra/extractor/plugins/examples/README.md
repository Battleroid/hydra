# Writing Custom Site Plugins for HLS Hydra

> **Full guide:** see [PLUGINS.md](../../../../../PLUGINS.md) at the project root for patterns covering API-based sites, authenticated sessions, token construction, and Playwright-based plugins.

Site plugins let you provide custom extraction logic for specific websites that
the built-in pipeline layers may not handle well (e.g. sites that require
special authentication flows, obfuscated stream URLs, or proprietary APIs).

## How Auto-Discovery Works

Any `.py` file placed in the `plugins/` package directory (this directory)
is automatically imported at startup. Alternatively, set the
`HYDRA_PLUGINS_DIR` environment variable to a directory of your choice — all
`.py` files there will be loaded as well.

Any class that:
1. Inherits from `SitePlugin`
2. Has a non-empty `HANDLES` list

...will be registered in the plugin registry automatically.

## Plugin Interface

```python
from hls_hydra.extractor.plugins.base_plugin import SitePlugin
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext, StreamFormat

class MySitePlugin(SitePlugin):
    # List of hostname patterns this plugin handles.
    # Supports fnmatch wildcards: *.example.com, cdn?.site.com, etc.
    HANDLES = ["www.mysite.com", "*.mysite.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        """
        Args:
            url: The page URL to extract a stream from.
            ctx: Shared extraction context (cookies, user agent, config).

        Returns:
            ExtractionResult with at minimum a stream_url set.

        Raises:
            Exception: Any exception causes the pipeline to log a warning
                       and continue to the next layer.
        """
        # Perform your custom extraction here.
        # You can use httpx, playwright, or any other library.
        stream_url = "https://cdn.mysite.com/stream/video.m3u8"
        return ExtractionResult(
            stream_url=stream_url,
            stream_format=StreamFormat.HLS,
            headers={"Referer": url},
            layer_used=0,
            extractor_name="MySitePlugin",
        )
```

## Complete Working Example

The example below shows a plugin for a fictional site that embeds the stream
URL in a `<meta>` tag:

```python
"""Plugin for fictional-video.example.com."""
from __future__ import annotations
import re
import httpx
from hls_hydra.extractor.plugins.base_plugin import SitePlugin
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext, StreamFormat


class FictionalVideoPlugin(SitePlugin):
    HANDLES = ["fictional-video.example.com", "www.fictional-video.example.com"]

    _META_RE = re.compile(r'<meta\s+name="stream-url"\s+content="([^"]+)"', re.IGNORECASE)

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        headers = {
            "User-Agent": ctx.user_agent,
            "Referer": url,
        }
        # Convert browser cookies list to a simple dict for httpx
        cookies = {c["name"]: c["value"] for c in ctx.browser_cookies if "name" in c}

        async with httpx.AsyncClient(follow_redirects=True, timeout=15) as client:
            resp = await client.get(url, headers=headers, cookies=cookies)
            resp.raise_for_status()

        match = self._META_RE.search(resp.text)
        if not match:
            # Return None to let the pipeline fall through to the next layer
            return None  # type: ignore[return-value]

        stream_url = match.group(1)
        fmt = StreamFormat.HLS if ".m3u8" in stream_url else StreamFormat.UNKNOWN

        return ExtractionResult(
            stream_url=stream_url,
            stream_format=fmt,
            headers={"Referer": url},
            extractor_name="FictionalVideoPlugin",
        )
```

## Tips

- Return `None` (not raise) when your plugin simply cannot find a stream —
  the pipeline will continue to the next layer.
- Raise an exception for genuine errors; the pipeline will log it and continue.
- Use `ctx.user_agent` for the browser UA string.
- Use `ctx.browser_cookies` (a list of dicts) if a Playwright layer ran before
  your plugin and captured session cookies.
- Keep plugins focused and fast; prefer returning `None` quickly over
  timing out.
