"""Layer 3: JS injection via Playwright addInitScript."""
from __future__ import annotations
import asyncio
import logging

from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat

logger = logging.getLogger(__name__)

_JS_HOOK = """
(function() {
  window.__hydra_streams = [];
  window.__hydra_found = false;

  function capture(url, type) {
    if (!url || typeof url !== 'string') return;
    if (url.includes('.m3u8') || url.includes('.mpd') ||
        type === 'mpegurl' || type === 'dash') {
      window.__hydra_streams.push({url, type, ts: Date.now()});
      window.__hydra_found = true;
    }
  }

  // Hook fetch
  const _fetch = window.fetch;
  window.fetch = async function(...args) {
    const url = typeof args[0] === 'string' ? args[0] : (args[0] && args[0].url) || '';
    const res = await _fetch.apply(this, args);
    capture(url, res.headers.get('content-type') || '');
    return res;
  };

  // Hook XHR
  const _open = XMLHttpRequest.prototype.open;
  XMLHttpRequest.prototype.open = function(method, url, ...rest) {
    capture(url, '');
    return _open.apply(this, [method, url, ...rest]);
  };

  // Hook MediaSource
  if (window.MediaSource) {
    const _addSourceBuffer = MediaSource.prototype.addSourceBuffer;
    MediaSource.prototype.addSourceBuffer = function(mime) {
      capture('mediasource:' + mime, mime);
      return _addSourceBuffer.apply(this, arguments);
    };
  }

  // Hook HTMLVideoElement src setter
  const _srcDescriptor = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, 'src');
  if (_srcDescriptor) {
    Object.defineProperty(HTMLMediaElement.prototype, 'src', {
      set(value) { capture(value, ''); _srcDescriptor.set.call(this, value); },
      get() { return _srcDescriptor.get.call(this); }
    });
  }
})();
"""


def _detect_format(url: str) -> StreamFormat:
    u = url.lower().split("?")[0]
    if ".m3u8" in u:
        return StreamFormat.HLS
    if ".mpd" in u:
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


class Layer3JSHook(BaseExtractor):
    LAYER_NUM = 3
    NAME = "js_hook"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        try:
            from playwright.async_api import async_playwright, TimeoutError as PWTimeout
        except ImportError as e:
            raise LayerUnsupportedError(f"playwright not available: {e}") from e

        async with async_playwright() as pw:
            browser = await pw.chromium.launch(
                headless=True,
                args=["--no-sandbox", "--disable-dev-shm-usage"],
            )
            try:
                context = await browser.new_context(
                    user_agent=ctx.user_agent,
                    ignore_https_errors=True,
                )
                await context.add_init_script(_JS_HOOK)
                page = await context.new_page()

                try:
                    await page.goto(url, timeout=15_000, wait_until="networkidle")
                except PWTimeout:
                    logger.debug("Layer3JSHook: page load timed out for %s", url)
                except Exception as e:
                    logger.debug("Layer3JSHook: navigation error for %s: %s", url, e)

                # Wait 8s for streams to appear
                await asyncio.sleep(8)

                # Read captured streams from injected JS
                streams = await page.evaluate("window.__hydra_streams")

                # Collect cookies
                cookies_list = await context.cookies()
                ctx.browser_cookies = cookies_list

            finally:
                await browser.close()

        if not streams:
            return None

        # Pick best: prefer m3u8 over mpd, skip mediasource: entries
        best_url = None
        for entry in streams:
            candidate = entry.get("url", "")
            if candidate.startswith("mediasource:"):
                continue
            if ".m3u8" in candidate.lower():
                best_url = candidate
                break
        if best_url is None:
            for entry in streams:
                candidate = entry.get("url", "")
                if candidate.startswith("mediasource:"):
                    continue
                best_url = candidate
                break

        if best_url is None:
            return None

        return ExtractionResult(
            stream_url=best_url,
            stream_format=_detect_format(best_url),
            cookies={c["name"]: c["value"] for c in ctx.browser_cookies},
            layer_used=self.LAYER_NUM,
            extractor_name=self.NAME,
        )
