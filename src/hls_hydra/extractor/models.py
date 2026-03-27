"""Data models for extraction results."""
from __future__ import annotations
import dataclasses
from enum import Enum
from typing import Any


class StreamFormat(str, Enum):
    HLS = "hls"
    DASH = "dash"
    MP4 = "mp4"
    UNKNOWN = "unknown"


@dataclasses.dataclass
class SegmentInfo:
    index: int
    url: str
    duration: float = 0.0
    byte_range: str | None = None  # e.g. "1234@5678"


@dataclasses.dataclass
class DRMInfo:
    detected: bool = False
    scheme: str = ""  # "aes128", "widevine", "playready", "fairplay"
    details: dict[str, Any] = dataclasses.field(default_factory=dict)


@dataclasses.dataclass
class ExtractionResult:
    stream_url: str                          # the m3u8, mpd, or direct video URL
    stream_format: StreamFormat = StreamFormat.UNKNOWN
    segments: list[SegmentInfo] = dataclasses.field(default_factory=list)
    headers: dict[str, str] = dataclasses.field(default_factory=dict)
    cookies: dict[str, str] = dataclasses.field(default_factory=dict)
    drm: DRMInfo = dataclasses.field(default_factory=DRMInfo)
    layer_used: int = -1                     # which pipeline layer found this
    extractor_name: str = ""
    metadata: dict[str, Any] = dataclasses.field(default_factory=dict)


@dataclasses.dataclass
class ExtractionContext:
    """Shared context passed to each extraction layer and plugin."""
    page_url: str
    config: dict[str, Any] = dataclasses.field(default_factory=dict)
    # populated by Playwright layers
    browser_cookies: list[dict] = dataclasses.field(default_factory=list)
    user_agent: str = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36"
