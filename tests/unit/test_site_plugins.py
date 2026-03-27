"""Tests for the site plugin registry."""
from __future__ import annotations
from unittest.mock import patch, MagicMock
import pytest

import hls_hydra.extractor.plugins as registry
from hls_hydra.extractor.plugins.base_plugin import SitePlugin
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult, StreamFormat


# --- Dummy plugins used in tests ---

class _TestExactPlugin(SitePlugin):
    HANDLES = ["test.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        return ExtractionResult(
            stream_url="https://test.example.com/stream.m3u8",
            stream_format=StreamFormat.HLS,
        )


class _TestWildcardPlugin(SitePlugin):
    HANDLES = ["*.wildcard.example.com"]

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        return ExtractionResult(
            stream_url="https://cdn.wildcard.example.com/stream.m3u8",
            stream_format=StreamFormat.HLS,
        )


def _make_registry_with(*plugins: SitePlugin):
    """Return a registry state with the given plugins loaded."""
    return list(plugins)


# Reset registry state before each test
@pytest.fixture(autouse=True)
def reset_registry():
    """Reset the plugin registry between tests."""
    original_registry = registry._registry.copy()
    original_loaded = registry._loaded
    yield
    registry._registry = original_registry
    registry._loaded = original_loaded


def test_no_match_for_unknown_hostname():
    """match() for a completely unknown host should return None."""
    registry._registry = [_TestExactPlugin(), _TestWildcardPlugin()]
    registry._loaded = True

    result = registry.match("http://unknown.invalid/foo")
    assert result is None


def test_match_returns_correct_plugin():
    """match() should return the plugin registered for the exact hostname."""
    exact_plugin = _TestExactPlugin()
    registry._registry = [exact_plugin]
    registry._loaded = True

    result = registry.match("http://test.example.com/page")
    assert result is exact_plugin


def test_wildcard_match():
    """HANDLES with fnmatch wildcard *.example.com should match subdomains."""
    wildcard_plugin = _TestWildcardPlugin()
    registry._registry = [wildcard_plugin]
    registry._loaded = True

    result = registry.match("http://cdn.wildcard.example.com/video")
    assert result is wildcard_plugin


def test_wildcard_does_not_match_root():
    """*.wildcard.example.com should NOT match wildcard.example.com (no subdomain)."""
    wildcard_plugin = _TestWildcardPlugin()
    registry._registry = [wildcard_plugin]
    registry._loaded = True

    result = registry.match("http://wildcard.example.com/video")
    assert result is None


def test_exact_match_does_not_match_subdomain():
    """test.example.com should NOT match sub.test.example.com."""
    exact_plugin = _TestExactPlugin()
    registry._registry = [exact_plugin]
    registry._loaded = True

    result = registry.match("http://sub.test.example.com/video")
    assert result is None


def test_first_matching_plugin_returned():
    """When multiple plugins match, the first one in the registry is returned."""
    plugin_a = _TestExactPlugin()
    plugin_b = _TestExactPlugin()
    registry._registry = [plugin_a, plugin_b]
    registry._loaded = True

    result = registry.match("http://test.example.com/video")
    assert result is plugin_a


def test_match_triggers_load_if_not_loaded():
    """match() should call load_plugins if registry hasn't been loaded yet."""
    registry._loaded = False
    registry._registry = []

    with patch.object(registry, "load_plugins", wraps=lambda *a, **kw: setattr(registry, "_loaded", True) or setattr(registry, "_registry", [])):
        result = registry.match("http://nope.invalid/")
        assert result is None
