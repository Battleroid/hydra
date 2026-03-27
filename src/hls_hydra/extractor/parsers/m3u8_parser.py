"""M3U8 playlist parser → SegmentInfo list."""
from __future__ import annotations
from urllib.parse import urljoin

import httpx
import m3u8

from hls_hydra.extractor.models import SegmentInfo
from hls_hydra.extractor.layers.layer7_drm import check_m3u8_drm


async def fetch_and_parse(
    url: str,
    headers: dict[str, str] | None = None,
    cookies: dict[str, str] | None = None,
) -> list[SegmentInfo]:
    """
    Fetch an M3U8 URL and return a flat list of SegmentInfo objects.
    For master playlists, automatically selects the highest-bandwidth variant.
    Raises ValueError if no segments found.
    """
    async with httpx.AsyncClient(follow_redirects=True, timeout=30) as client:
        resp = await client.get(url, headers=headers or {}, cookies=cookies or {})
        resp.raise_for_status()
        content = resp.text

    # DRM check
    drm = check_m3u8_drm(content)
    if drm.detected:
        from hls_hydra.extractor.base import DRMDetectedError
        raise DRMDetectedError(drm)

    playlist = m3u8.loads(content, uri=url)

    # Master playlist: pick highest bandwidth variant
    if playlist.is_variant:
        best = max(playlist.playlists, key=lambda p: p.stream_info.bandwidth or 0)
        variant_url = urljoin(url, best.uri)
        return await fetch_and_parse(variant_url, headers=headers, cookies=cookies)

    segments = []
    for i, seg in enumerate(playlist.segments):
        seg_url = urljoin(url, seg.uri) if not seg.uri.startswith("http") else seg.uri
        byte_range = None
        if seg.byterange:
            byte_range = seg.byterange
        segments.append(SegmentInfo(
            index=i,
            url=seg_url,
            duration=seg.duration or 0.0,
            byte_range=byte_range,
        ))

    if not segments:
        raise ValueError(f"No segments found in playlist: {url}")

    return segments


def parse_from_string(content: str, base_url: str = "") -> list[SegmentInfo]:
    """Parse M3U8 content string synchronously."""
    if not content.strip():
        raise ValueError("Empty M3U8 content")

    playlist = m3u8.loads(content, uri=base_url)
    if playlist.is_variant:
        raise ValueError("Cannot parse master playlist from string without fetching variant")

    segments = []
    for i, seg in enumerate(playlist.segments):
        if base_url and not seg.uri.startswith("http"):
            seg_url = urljoin(base_url, seg.uri)
        else:
            seg_url = seg.uri
        segments.append(SegmentInfo(index=i, url=seg_url, duration=seg.duration or 0.0))

    if not segments:
        raise ValueError("No segments found in M3U8 content")

    return segments
