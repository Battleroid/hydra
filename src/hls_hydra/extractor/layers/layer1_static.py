"""Layer 1: Static HTML/JS scraper — regex-scan fetched page for m3u8/mpd URLs."""
from __future__ import annotations
import re
from urllib.parse import urljoin, urlparse

import httpx

from hls_hydra.extractor.base import BaseExtractor
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat

# Patterns to find stream URLs in page source
_PATTERNS: list[re.Pattern[str]] = [
    re.compile(r'["\']([^"\']*\.m3u8[^"\']*)["\']'),
    re.compile(r'["\']([^"\']*\.mpd[^"\']*)["\']'),
    re.compile(r'src\s*=\s*["\']([^"\']+\.m3u8[^"\']*)["\']'),
    re.compile(r'src\s*=\s*["\']([^"\']+\.mpd[^"\']*)["\']'),
    # data-src attributes
    re.compile(r'data-src\s*=\s*["\']([^"\']+\.m3u8[^"\']*)["\']'),
    re.compile(r'data-src\s*=\s*["\']([^"\']+\.mpd[^"\']*)["\']'),
    # <source> tags
    re.compile(r'<source[^>]+src\s*=\s*["\']([^"\']+\.m3u8[^"\']*)["\']'),
    re.compile(r'<source[^>]+src\s*=\s*["\']([^"\']+\.mpd[^"\']*)["\']'),
]

_BROWSER_HEADERS = {
    "Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
    "Accept-Language": "en-US,en;q=0.9",
    "Accept-Encoding": "gzip, deflate, br",
    "Connection": "keep-alive",
    "Upgrade-Insecure-Requests": "1",
}


def _is_valid_url_candidate(candidate: str) -> bool:
    """Filter out fragments, data URIs, very short strings, strings with spaces."""
    if not candidate or len(candidate) < 5:
        return False
    if candidate.startswith("#"):
        return False
    if candidate.startswith("data:"):
        return False
    if " " in candidate:
        return False
    return True


def _detect_format(url: str) -> StreamFormat:
    path = urlparse(url).path.lower()
    if ".m3u8" in path:
        return StreamFormat.HLS
    if ".mpd" in path:
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


def _extract_candidates(html: str, base_url: str) -> list[tuple[str, StreamFormat]]:
    """Return (absolute_url, format) pairs found in the HTML, deduplicated."""
    seen: set[str] = set()
    results: list[tuple[str, StreamFormat]] = []

    for pattern in _PATTERNS:
        for match in pattern.finditer(html):
            candidate = match.group(1)
            if not _is_valid_url_candidate(candidate):
                continue
            # Resolve relative URLs
            if not candidate.startswith(("http://", "https://", "//")):
                candidate = urljoin(base_url, candidate)
            elif candidate.startswith("//"):
                candidate = "https:" + candidate
            if candidate in seen:
                continue
            seen.add(candidate)
            results.append((candidate, _detect_format(candidate)))

    return results


class Layer1Static(BaseExtractor):
    LAYER_NUM = 1
    NAME = "static"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        headers = dict(_BROWSER_HEADERS)
        headers["User-Agent"] = ctx.user_agent

        async with httpx.AsyncClient(follow_redirects=True, timeout=15) as client:
            try:
                resp = await client.get(url, headers=headers)
                resp.raise_for_status()
                html = resp.text
                final_url = str(resp.url)
            except httpx.HTTPError:
                return None

        candidates = _extract_candidates(html, final_url)
        if not candidates:
            return None

        # Prefer https m3u8, then any m3u8, then mpd
        def _score(item: tuple[str, StreamFormat]) -> int:
            candidate_url, fmt = item
            score = 0
            if fmt == StreamFormat.HLS:
                score += 10
            if candidate_url.startswith("https://"):
                score += 5
            return score

        candidates.sort(key=_score, reverse=True)
        best_url, best_fmt = candidates[0]

        return ExtractionResult(
            stream_url=best_url,
            stream_format=best_fmt,
            layer_used=self.LAYER_NUM,
            extractor_name=self.NAME,
        )
