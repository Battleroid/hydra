"""Layer 2: Playwright CDP network intercept."""
from __future__ import annotations
import asyncio
import logging

from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat

logger = logging.getLogger(__name__)

_STREAM_CONTENT_TYPES = {
    "application/vnd.apple.mpegurl",
    "application/x-mpegurl",
    "application/dash+xml",
}

_STREAM_ACCEPT_TYPES = {
    "application/vnd.apple.mpegurl",
    "application/x-mpegurl",
    "application/dash+xml",
}


def _is_stream_url(url: str) -> bool:
    u = url.lower().split("?")[0]
    return ".m3u8" in u or ".mpd" in u


def _detect_format(url: str) -> StreamFormat:
    u = url.lower().split("?")[0]
    if ".m3u8" in u:
        return StreamFormat.HLS
    if ".mpd" in u:
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


class Layer2CDP(BaseExtractor):
    LAYER_NUM = 2
    NAME = "cdp"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        try:
            from playwright.async_api import async_playwright, TimeoutError as PWTimeout
        except ImportError as e:
            raise LayerUnsupportedError(f"playwright not available: {e}") from e

        found_streams: list[str] = []

        async with async_playwright() as pw:
            browser = await pw.chromium.launch(
                headless=True,
                args=["--no-sandbox", "--disable-dev-shm-usage"],
            )
            try:
                context = browser.new_context(
                    user_agent=ctx.user_agent,
                    ignore_https_errors=True,
                )
                # Playwright returns a coroutine for new_context
                if asyncio.iscoroutine(context):
                    context = await context

                def _on_response(response):
                    resp_url = response.url
                    ct = response.headers.get("content-type", "").lower().split(";")[0].strip()
                    if _is_stream_url(resp_url) or ct in _STREAM_CONTENT_TYPES:
                        if resp_url not in found_streams:
                            found_streams.append(resp_url)

                def _on_request(request):
                    req_url = request.url
                    accept = request.headers.get("accept", "").lower()
                    if _is_stream_url(req_url):
                        if req_url not in found_streams:
                            found_streams.append(req_url)
                    for at in _STREAM_ACCEPT_TYPES:
                        if at in accept and req_url not in found_streams:
                            found_streams.append(req_url)

                context.on("response", _on_response)
                context.on("request", _on_request)

                page = await context.new_page()
                page.on("response", _on_response)

                try:
                    await page.goto(url, timeout=15_000, wait_until="networkidle")
                except PWTimeout:
                    logger.debug("Layer2CDP: page load timed out for %s, checking collected streams", url)
                except Exception as e:
                    logger.debug("Layer2CDP: navigation error for %s: %s", url, e)

                # If nothing found yet, try clicking play button
                if not found_streams:
                    try:
                        await page.click(
                            'button[aria-label*="play" i], .play-button, video',
                            timeout=2000,
                        )
                        await asyncio.sleep(3)
                    except Exception:
                        pass

                # Collect cookies
                cookies_list = await context.cookies()
                ctx.browser_cookies = cookies_list

            finally:
                await browser.close()

        if not found_streams:
            return None

        stream_url = found_streams[0]
        return ExtractionResult(
            stream_url=stream_url,
            stream_format=_detect_format(stream_url),
            cookies={c["name"]: c["value"] for c in ctx.browser_cookies},
            layer_used=self.LAYER_NUM,
            extractor_name=self.NAME,
        )
