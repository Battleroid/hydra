"""Layer 4: mitmproxy integration — run mitmdump as subprocess, use as Playwright proxy."""
from __future__ import annotations
import asyncio
import logging
import re
import shutil
import socket
import subprocess
import sys

from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat

logger = logging.getLogger(__name__)

_STREAM_RE = re.compile(r'https?://[^\s"\'<>]+\.(?:m3u8|mpd)[^\s"\'<>]*')


def _find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("", 0))
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        return s.getsockname()[1]


def _detect_format(url: str) -> StreamFormat:
    u = url.lower().split("?")[0]
    if ".m3u8" in u:
        return StreamFormat.HLS
    if ".mpd" in u:
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


class Layer4Mitm(BaseExtractor):
    LAYER_NUM = 4
    NAME = "mitm"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        # Check mitmproxy is available
        if not shutil.which("mitmdump"):
            raise LayerUnsupportedError("mitmdump not found on PATH")

        try:
            from playwright.async_api import async_playwright, TimeoutError as PWTimeout
        except ImportError as e:
            raise LayerUnsupportedError(f"playwright not available: {e}") from e

        port = _find_free_port()
        mitm_proc = None
        found_streams: list[str] = []

        mitm_proc = await asyncio.create_subprocess_exec(
            "mitmdump",
            "--quiet",
            "--set", "stream_large_bodies=1",
            "-p", str(port),
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
        )

        # Give mitmproxy a moment to start
        await asyncio.sleep(1)

        try:
            async with async_playwright() as pw:
                browser = await pw.chromium.launch(
                    headless=True,
                    args=["--no-sandbox", "--disable-dev-shm-usage"],
                )
                try:
                    context = await browser.new_context(
                        user_agent=ctx.user_agent,
                        ignore_https_errors=True,
                        proxy={"server": f"http://localhost:{port}"},
                    )
                    page = await context.new_page()

                    try:
                        await page.goto(url, timeout=15_000, wait_until="networkidle")
                    except PWTimeout:
                        logger.debug("Layer4Mitm: page load timed out for %s", url)
                    except Exception as e:
                        logger.debug("Layer4Mitm: navigation error: %s", e)

                    # Wait for more traffic
                    await asyncio.sleep(10)

                    # Collect cookies
                    ctx.browser_cookies = await context.cookies()
                finally:
                    await browser.close()
        finally:
            if mitm_proc and mitm_proc.returncode is None:
                mitm_proc.terminate()
                try:
                    stdout, _ = await asyncio.wait_for(mitm_proc.communicate(), timeout=5)
                    if stdout:
                        output = stdout.decode(errors="replace")
                        for match in _STREAM_RE.finditer(output):
                            stream_url = match.group(0)
                            if stream_url not in found_streams:
                                found_streams.append(stream_url)
                except asyncio.TimeoutError:
                    mitm_proc.kill()
                    await mitm_proc.wait()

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
