"""Tests for M3U8 parser."""
from __future__ import annotations
from pathlib import Path
import pytest

from hls_hydra.extractor.parsers.m3u8_parser import parse_from_string
from hls_hydra.extractor.models import SegmentInfo

FIXTURES_DIR = Path(__file__).parent.parent / "fixtures"
SAMPLE_M3U8 = FIXTURES_DIR / "sample.m3u8"


def _load_fixture(name: str) -> str:
    return (FIXTURES_DIR / name).read_text()


def test_parse_simple_playlist():
    """Loading sample.m3u8 should produce 3 segments."""
    content = _load_fixture("sample.m3u8")
    segments = parse_from_string(content, base_url="http://localhost:9999/hls/")
    assert len(segments) == 3


def test_segment_urls_correct():
    """Segment index, url, and duration should be correct."""
    content = _load_fixture("sample.m3u8")
    segments = parse_from_string(content, base_url="http://localhost:9999/hls/")

    assert segments[0].index == 0
    assert "segment_000.ts" in segments[0].url
    assert segments[0].duration == pytest.approx(10.0)

    assert segments[1].index == 1
    assert "segment_001.ts" in segments[1].url

    assert segments[2].index == 2
    assert "segment_002.ts" in segments[2].url


def test_segment_urls_are_absolute():
    """Segments with relative URIs should be resolved to absolute URLs."""
    content = _load_fixture("sample.m3u8")
    segments = parse_from_string(content, base_url="http://localhost:9999/hls/")
    for seg in segments:
        assert seg.url.startswith("http"), f"Expected absolute URL, got: {seg.url}"


def test_parse_empty_raises():
    """Parsing empty content should raise ValueError."""
    with pytest.raises(ValueError):
        parse_from_string("", base_url="http://localhost/")


def test_parse_whitespace_only_raises():
    """Parsing whitespace-only content should raise ValueError."""
    with pytest.raises(ValueError):
        parse_from_string("   \n  ", base_url="http://localhost/")


def test_parse_inline_content():
    """Parse M3U8 content provided inline."""
    content = """#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:6
#EXT-X-MEDIA-SEQUENCE:0
#EXTINF:6.0,
seg0.ts
#EXTINF:6.0,
seg1.ts
#EXT-X-ENDLIST
"""
    segments = parse_from_string(content, base_url="https://cdn.example.com/stream/")
    assert len(segments) == 2
    assert segments[0].url == "https://cdn.example.com/stream/seg0.ts"
    assert segments[1].url == "https://cdn.example.com/stream/seg1.ts"
    assert segments[0].duration == pytest.approx(6.0)
