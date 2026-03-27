"""Layer 5: yt-dlp oracle."""
from __future__ import annotations
import asyncio
import logging
from typing import Any

from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import DRMInfo, ExtractionContext, ExtractionResult, StreamFormat

logger = logging.getLogger(__name__)


def _detect_format_from_protocol(protocol: str) -> StreamFormat:
    if protocol in ("m3u8", "m3u8_native"):
        return StreamFormat.HLS
    if protocol in ("http_dash_segments", "dash"):
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


def _pick_best_format(formats: list[dict[str, Any]]) -> dict[str, Any] | None:
    """Pick best format: prefer HLS/DASH streams by highest tbr/height."""
    if not formats:
        return None

    # Separate streaming formats from direct http
    stream_fmts = [
        f for f in formats
        if f.get("protocol", "").startswith(("m3u8", "dash", "http_dash"))
    ]
    direct_fmts = [
        f for f in formats
        if not f.get("protocol", "").startswith(("m3u8", "dash", "http_dash"))
    ]

    def _score(f: dict[str, Any]) -> float:
        tbr = f.get("tbr") or 0.0
        height = f.get("height") or 0
        return tbr + height * 0.1

    candidates = stream_fmts or direct_fmts
    if not candidates:
        return None

    return max(candidates, key=_score)


def _extract_sync(ydl_opts: dict, url: str) -> dict[str, Any]:
    import yt_dlp
    with yt_dlp.YoutubeDL(ydl_opts) as ydl:
        return ydl.extract_info(url, download=False)


class Layer5YtDlp(BaseExtractor):
    LAYER_NUM = 5
    NAME = "yt_dlp"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        try:
            import yt_dlp
        except ImportError as e:
            raise LayerUnsupportedError(f"yt-dlp not available: {e}") from e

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
        try:
            info = await loop.run_in_executor(None, _extract_sync, ydl_opts, url)
        except yt_dlp.utils.DownloadError as e:
            logger.debug("Layer5YtDlp: DownloadError for %s: %s", url, e)
            # Re-raise so the pipeline includes this in the error summary
            raise
        except Exception as e:
            logger.debug("Layer5YtDlp: unexpected error for %s: %s", url, e)
            raise

        if info is None:
            return None

        # Check DRM
        from hls_hydra.extractor.layers.layer7_drm import check_yt_dlp_drm
        drm = check_yt_dlp_drm(info)

        # Get formats list
        formats = info.get("formats") or []
        if not formats and info.get("url"):
            # Single format info
            formats = [info]

        best = _pick_best_format(formats)
        if best is None:
            return None

        # Determine stream URL: manifest_url preferred for HLS/DASH
        stream_url = best.get("manifest_url") or best.get("url")
        if not stream_url:
            return None

        protocol = best.get("protocol", "")
        fmt = _detect_format_from_protocol(protocol)
        if fmt == StreamFormat.UNKNOWN and stream_url:
            if ".m3u8" in stream_url:
                fmt = StreamFormat.HLS
            elif ".mpd" in stream_url:
                fmt = StreamFormat.DASH

        # Collect headers from yt-dlp (auth tokens etc.)
        headers: dict[str, str] = {}
        http_headers = best.get("http_headers") or info.get("http_headers") or {}
        for k, v in http_headers.items():
            if isinstance(v, str):
                headers[k] = v

        return ExtractionResult(
            stream_url=stream_url,
            stream_format=fmt,
            headers=headers,
            drm=drm,
            layer_used=self.LAYER_NUM,
            extractor_name=self.NAME,
            metadata={
                "title": info.get("title", ""),
                "duration": info.get("duration"),
                "tbr": best.get("tbr"),
                "height": best.get("height"),
            },
        )
