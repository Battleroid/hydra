"""YouTube / youtu.be site plugin — delegates straight to yt-dlp."""
from __future__ import annotations
import asyncio
import logging
from typing import Any

from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat
from hls_hydra.extractor.plugins.base_plugin import SitePlugin

logger = logging.getLogger(__name__)


def _extract_sync(ydl_opts: dict, url: str) -> dict[str, Any]:
    import yt_dlp
    with yt_dlp.YoutubeDL(ydl_opts) as ydl:
        return ydl.extract_info(url, download=False)


def _pick_best_format(formats: list[dict[str, Any]]) -> dict[str, Any] | None:
    if not formats:
        return None

    def _has_video(f: dict) -> bool:
        return f.get("vcodec") not in (None, "none", "")

    def _has_audio(f: dict) -> bool:
        return f.get("acodec") not in (None, "none", "")

    def _score(f: dict[str, Any]) -> float:
        return (f.get("tbr") or 0.0) + (f.get("height") or 0) * 0.1

    # First preference: progressive formats with BOTH video AND audio.
    # These are self-contained (≤720p for YouTube) and don't need muxing.
    progressive = [f for f in formats if _has_video(f) and _has_audio(f)]
    if progressive:
        return max(progressive, key=_score)

    # Fallback: best available (video-only or audio-only DASH fragment)
    return max(formats, key=_score)


class YouTubePlugin(SitePlugin):
    HANDLES = ["www.youtube.com", "youtube.com", "youtu.be", "m.youtube.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        try:
            import yt_dlp
        except ImportError as exc:
            raise RuntimeError("yt-dlp is required for YouTube extraction") from exc

        cfg = ctx.config or {}
        ydl_opts: dict[str, Any] = {
            "quiet": True,
            "no_warnings": True,
            "extract_flat": False,
            "nocheckcertificate": cfg.get("nocheckcertificate", False),
        }
        if cfg.get("cookies_file"):
            ydl_opts["cookiefile"] = cfg["cookies_file"]
        if cfg.get("cookies_from_browser"):
            ydl_opts["cookiesfrombrowser"] = (cfg["cookies_from_browser"],)

        loop = asyncio.get_event_loop()
        # Let DownloadError propagate — the pipeline will surface it in the error list
        info = await loop.run_in_executor(None, _extract_sync, ydl_opts, url)

        if info is None:
            raise RuntimeError("yt-dlp returned no info for YouTube URL")

        formats = info.get("formats") or []
        if not formats and info.get("url"):
            formats = [info]

        best = _pick_best_format(formats)
        if best is None:
            raise RuntimeError("yt-dlp found no usable format for YouTube URL")

        stream_url = best.get("manifest_url") or best.get("url")
        if not stream_url:
            raise RuntimeError("yt-dlp format has no stream URL")

        protocol = best.get("protocol", "")
        if protocol.startswith(("m3u8",)):
            fmt = StreamFormat.HLS
        elif protocol.startswith(("dash", "http_dash")):
            fmt = StreamFormat.DASH
        elif ".m3u8" in (stream_url or ""):
            fmt = StreamFormat.HLS
        elif ".mpd" in (stream_url or ""):
            fmt = StreamFormat.DASH
        else:
            fmt = StreamFormat.UNKNOWN

        headers: dict[str, str] = {}
        http_headers = best.get("http_headers") or info.get("http_headers") or {}
        for k, v in http_headers.items():
            if isinstance(v, str):
                headers[k] = v

        return ExtractionResult(
            stream_url=stream_url,
            stream_format=fmt,
            headers=headers,
            layer_used=0,
            extractor_name="plugin:YouTubePlugin",
            metadata={
                "title": info.get("title", ""),
                "duration": info.get("duration"),
                "tbr": best.get("tbr"),
                "height": best.get("height"),
            },
        )
