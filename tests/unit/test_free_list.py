"""Unit tests for free proxy list loader."""
from __future__ import annotations

import pytest
import respx
import httpx

from hls_hydra.proxy.free_list import _parse_lines, fetch_proxy_list, load_free_proxies


# ---------------------------------------------------------------------------
# _parse_lines
# ---------------------------------------------------------------------------

class TestParseLines:
    def test_plain_ip_port(self):
        text = "1.2.3.4:8080\n5.6.7.8:3128\n"
        result = _parse_lines(text)
        assert result == [("1.2.3.4", 8080, "http"), ("5.6.7.8", 3128, "http")]

    def test_with_http_scheme(self):
        result = _parse_lines("http://10.0.0.1:3128")
        assert result == [("10.0.0.1", 3128, "http")]

    def test_with_socks5_scheme(self):
        result = _parse_lines("socks5://10.0.0.1:1080")
        assert result == [("10.0.0.1", 1080, "socks5")]

    def test_skips_comments(self):
        text = "# comment\n1.2.3.4:80\n# another"
        result = _parse_lines(text)
        assert result == [("1.2.3.4", 80, "http")]

    def test_skips_blank_lines(self):
        text = "\n\n1.2.3.4:80\n\n"
        result = _parse_lines(text)
        assert len(result) == 1

    def test_skips_invalid_port(self):
        # Port 0 or > 65535 should be rejected
        result = _parse_lines("1.2.3.4:0\n1.2.3.4:99999")
        assert result == []

    def test_mixed_content(self):
        text = (
            "# Public proxies\n"
            "1.1.1.1:8080\n"
            "socks5://2.2.2.2:1080\n"
            "not a proxy line\n"
            "3.3.3.3:3128\n"
        )
        result = _parse_lines(text)
        assert len(result) == 3
        assert ("2.2.2.2", 1080, "socks5") in result


# ---------------------------------------------------------------------------
# fetch_proxy_list — URL source (mocked with respx)
# ---------------------------------------------------------------------------

class TestFetchProxyList:
    @pytest.mark.asyncio
    @respx.mock
    async def test_fetch_from_url(self):
        respx.get("http://proxy-list.example.com/list.txt").mock(
            return_value=httpx.Response(200, text="1.2.3.4:8080\n5.6.7.8:3128\n")
        )
        result = await fetch_proxy_list("http://proxy-list.example.com/list.txt")
        assert len(result) == 2
        assert ("1.2.3.4", 8080, "http") in result

    @pytest.mark.asyncio
    @respx.mock
    async def test_fetch_raises_on_http_error(self):
        respx.get("http://proxy-list.example.com/bad.txt").mock(
            return_value=httpx.Response(404)
        )
        with pytest.raises(httpx.HTTPStatusError):
            await fetch_proxy_list("http://proxy-list.example.com/bad.txt")

    @pytest.mark.asyncio
    async def test_fetch_from_file(self, tmp_path):
        proxy_file = tmp_path / "proxies.txt"
        proxy_file.write_text("10.0.0.1:8080\n10.0.0.2:3128\n")
        result = await fetch_proxy_list(str(proxy_file))
        assert len(result) == 2

    @pytest.mark.asyncio
    async def test_fetch_file_not_found(self):
        with pytest.raises(FileNotFoundError):
            await fetch_proxy_list("/nonexistent/path/proxies.txt")


# ---------------------------------------------------------------------------
# load_free_proxies — integration with a mock ProxyManager
# ---------------------------------------------------------------------------

class MockProxyManager:
    def __init__(self):
        self.added: list[tuple[str, int, str]] = []

    async def add_proxy(self, ip, port, proxy_type="http", **_):
        self.added.append((ip, port, proxy_type))


class TestLoadFreeProxies:
    @pytest.mark.asyncio
    @respx.mock
    async def test_no_check_adds_all(self):
        respx.get("http://example.com/proxies.txt").mock(
            return_value=httpx.Response(200, text="1.1.1.1:8080\n2.2.2.2:3128\n")
        )
        mgr = MockProxyManager()
        n = await load_free_proxies(
            "http://example.com/proxies.txt", mgr, check_before_add=False
        )
        assert n == 2
        assert len(mgr.added) == 2

    @pytest.mark.asyncio
    @respx.mock
    async def test_empty_list_returns_zero(self):
        respx.get("http://example.com/empty.txt").mock(
            return_value=httpx.Response(200, text="# no proxies here\n")
        )
        mgr = MockProxyManager()
        n = await load_free_proxies(
            "http://example.com/empty.txt", mgr, check_before_add=False
        )
        assert n == 0
        assert mgr.added == []

    @pytest.mark.asyncio
    async def test_check_before_add_filters_dead(self, tmp_path, monkeypatch):
        """Only proxies that pass check_proxy() should be added."""
        proxy_file = tmp_path / "proxies.txt"
        proxy_file.write_text("1.1.1.1:8080\n2.2.2.2:3128\n")

        # Mock check_proxy: only 1.1.1.1 passes
        async def mock_check(url, **_):
            return "1.1.1.1" in url

        monkeypatch.setattr("hls_hydra.proxy.free_list.check_proxy", mock_check)

        mgr = MockProxyManager()
        n = await load_free_proxies(str(proxy_file), mgr, check_before_add=True)
        assert n == 1
        assert mgr.added == [("1.1.1.1", 8080, "http")]

    @pytest.mark.asyncio
    async def test_check_before_add_all_pass(self, tmp_path, monkeypatch):
        proxy_file = tmp_path / "proxies.txt"
        proxy_file.write_text("1.1.1.1:8080\n2.2.2.2:3128\n3.3.3.3:1080\n")

        async def mock_check(url, **_):
            return True

        monkeypatch.setattr("hls_hydra.proxy.free_list.check_proxy", mock_check)

        mgr = MockProxyManager()
        n = await load_free_proxies(str(proxy_file), mgr, check_before_add=True)
        assert n == 3
