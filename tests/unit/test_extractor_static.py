"""Tests for Layer1Static (static HTML/JS scraper)."""
from __future__ import annotations
import pytest
import respx
import httpx

from hls_hydra.extractor.layers.layer1_static import Layer1Static
from hls_hydra.extractor.models import ExtractionContext, StreamFormat


def _ctx(url: str = "http://example.com/video") -> ExtractionContext:
    return ExtractionContext(page_url=url)


@pytest.mark.asyncio
async def test_finds_m3u8_in_script_tag():
    """HTML with m3u8 URL inside a <script> tag should be found."""
    html = "<html><body><script>var url='https://cdn.example.com/stream.m3u8'</script></body></html>"
    with respx.mock:
        respx.get("http://example.com/video").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract("http://example.com/video", _ctx())

    assert result is not None
    assert "stream.m3u8" in result.stream_url
    assert result.stream_format == StreamFormat.HLS


@pytest.mark.asyncio
async def test_finds_mpd_in_data_attribute():
    """HTML with MPD URL in data-src attribute should be found."""
    html = '<html><body><div data-src="https://cdn.example.com/manifest.mpd"></div></body></html>'
    with respx.mock:
        respx.get("http://example.com/video").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract("http://example.com/video", _ctx())

    assert result is not None
    assert "manifest.mpd" in result.stream_url
    assert result.stream_format == StreamFormat.DASH


@pytest.mark.asyncio
async def test_finds_quoted_m3u8_url():
    """HTML with a bare quoted m3u8 URL should be found."""
    html = '<html><body><script>player.src = "https://cdn.example.com/stream.m3u8?token=abc"</script></body></html>'
    with respx.mock:
        respx.get("http://example.com/video").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract("http://example.com/video", _ctx())

    assert result is not None
    assert "cdn.example.com" in result.stream_url
    assert ".m3u8" in result.stream_url


@pytest.mark.asyncio
async def test_ignores_fragment_urls():
    """Fragment-only URLs (#...) should be ignored."""
    html = "<html><body><script>var x='#stream.m3u8'</script></body></html>"
    with respx.mock:
        respx.get("http://example.com/video").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract("http://example.com/video", _ctx())

    assert result is None


@pytest.mark.asyncio
async def test_no_stream_returns_none():
    """Clean HTML with no stream URLs returns None."""
    html = "<html><body><p>Hello world</p></body></html>"
    with respx.mock:
        respx.get("http://example.com/video").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract("http://example.com/video", _ctx())

    assert result is None


@pytest.mark.asyncio
async def test_relative_url_resolved():
    """A relative m3u8 path should be resolved against the page URL."""
    html = "<html><body><script>var url='stream.m3u8'</script></body></html>"
    with respx.mock:
        respx.get("http://example.com/video/page").mock(
            return_value=httpx.Response(200, text=html)
        )
        layer = Layer1Static()
        result = await layer.extract(
            "http://example.com/video/page",
            _ctx("http://example.com/video/page")
        )

    assert result is not None
    assert result.stream_url.startswith("http")
    assert "stream.m3u8" in result.stream_url
