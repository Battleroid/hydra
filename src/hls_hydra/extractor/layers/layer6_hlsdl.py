"""Layer 6: Streamlink fallback + ffprobe direct probe."""
from __future__ import annotations
import asyncio
import json
import logging

from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat

logger = logging.getLogger(__name__)

_QUALITY_PREFERENCE = ["best", "1080p", "720p", "480p", "360p", "worst"]


def _detect_format(url: str) -> StreamFormat:
    u = url.lower().split("?")[0]
    if ".m3u8" in u:
        return StreamFormat.HLS
    if ".mpd" in u:
        return StreamFormat.DASH
    return StreamFormat.UNKNOWN


async def _try_streamlink(url: str, ctx: ExtractionContext) -> ExtractionResult | None:
    try:
        import streamlink
        import streamlink.exceptions
    except ImportError:
        return None

    loop = asyncio.get_event_loop()

    def _fetch_streams():
        sl = streamlink.Streamlink()
        return sl.streams(url)

    try:
        streams = await loop.run_in_executor(None, _fetch_streams)
    except streamlink.exceptions.NoPluginError:
        logger.debug("Layer6HlsDl: streamlink has no plugin for %s", url)
        return None
    except Exception as e:
        logger.debug("Layer6HlsDl: streamlink error for %s: %s", url, e)
        return None

    if not streams:
        return None

    for quality in _QUALITY_PREFERENCE:
        if quality in streams:
            stream = streams[quality]
            stream_url = stream.url if hasattr(stream, "url") else str(stream)
            fmt = _detect_format(stream_url)
            return ExtractionResult(
                stream_url=stream_url,
                stream_format=fmt,
                layer_used=6,
                extractor_name=f"streamlink:{quality}",
            )

    # Fall back to first available
    quality, stream = next(iter(streams.items()))
    stream_url = stream.url if hasattr(stream, "url") else str(stream)
    return ExtractionResult(
        stream_url=stream_url,
        stream_format=_detect_format(stream_url),
        layer_used=6,
        extractor_name=f"streamlink:{quality}",
    )


async def _try_ffprobe(url: str) -> ExtractionResult | None:
    try:
        proc = await asyncio.create_subprocess_exec(
            "ffprobe",
            "-v", "quiet",
            "-print_format", "json",
            "-show_streams",
            url,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )
        stdout, _ = await asyncio.wait_for(proc.communicate(), timeout=20)
    except FileNotFoundError:
        logger.debug("Layer6HlsDl: ffprobe not found")
        return None
    except asyncio.TimeoutError:
        logger.debug("Layer6HlsDl: ffprobe timed out for %s", url)
        return None
    except Exception as e:
        logger.debug("Layer6HlsDl: ffprobe error: %s", e)
        return None

    try:
        data = json.loads(stdout)
    except json.JSONDecodeError:
        return None

    streams = data.get("streams", [])
    has_video = any(s.get("codec_type") == "video" for s in streams)
    if not has_video:
        return None

    # Determine format from URL
    fmt = _detect_format(url)
    if fmt == StreamFormat.UNKNOWN:
        fmt = StreamFormat.MP4

    return ExtractionResult(
        stream_url=url,
        stream_format=fmt,
        layer_used=6,
        extractor_name="ffprobe",
    )


class Layer6HlsDl(BaseExtractor):
    LAYER_NUM = 6
    NAME = "hlsdl"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        # Try streamlink first
        result = await _try_streamlink(url, ctx)
        if result is not None:
            return result

        # Try ffprobe direct probe
        result = await _try_ffprobe(url)
        if result is not None:
            return result

        # Both failed — signal unsupported
        raise LayerUnsupportedError(
            "streamlink has no plugin and ffprobe found no video streams"
        )
