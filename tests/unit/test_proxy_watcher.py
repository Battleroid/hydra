"""Unit tests for ProxyListWatcher."""
from __future__ import annotations

import hashlib
import pytest

from hls_hydra.proxy.watcher import ProxyListWatcher, _sha256


# ── helpers ──────────────────────────────────────────────────────────────────

class MockProxyManager:
    def __init__(self, sources=None):
        self.reloaded: list[str] = []

        class _Settings:
            proxy_free_list_sources = sources or []
            proxy_free_list_check_before_add = False

        self._settings = _Settings()

    async def add_proxy(self, **_): pass


def _h(text: str) -> str:
    return hashlib.sha256(text.encode()).hexdigest()


# ── _sha256 ───────────────────────────────────────────────────────────────────

def test_sha256_deterministic():
    assert _sha256("hello") == _sha256("hello")
    assert _sha256("hello") != _sha256("world")


# ── seed ─────────────────────────────────────────────────────────────────────

@pytest.mark.asyncio
async def test_seed_stores_hashes(tmp_path):
    f = tmp_path / "proxies.txt"
    f.write_text("1.2.3.4:8080\n")

    watcher = ProxyListWatcher()
    await watcher.seed([str(f)])

    assert str(f) in watcher._hashes
    assert watcher._hashes[str(f)] == _h("1.2.3.4:8080\n")


@pytest.mark.asyncio
async def test_seed_missing_file_skips(tmp_path):
    watcher = ProxyListWatcher()
    await watcher.seed([str(tmp_path / "nonexistent.txt")])
    assert watcher._hashes == {}


# ── check_all — no change ─────────────────────────────────────────────────────

@pytest.mark.asyncio
async def test_no_reload_when_content_unchanged(tmp_path, monkeypatch):
    f = tmp_path / "proxies.txt"
    f.write_text("1.2.3.4:8080\n")

    reloads = []
    async def fake_load(source, proxy_manager, **_):
        reloads.append(source)
        return 0

    monkeypatch.setattr("hls_hydra.proxy.watcher.load_free_proxies", fake_load, raising=False)

    mgr = MockProxyManager(sources=[str(f)])
    watcher = ProxyListWatcher()
    await watcher.seed([str(f)])          # prime hashes
    result = await watcher.check_all(mgr) # file unchanged

    assert result == []
    assert reloads == []


# ── check_all — content changed ───────────────────────────────────────────────

@pytest.mark.asyncio
async def test_reloads_when_content_changes(tmp_path, monkeypatch):
    f = tmp_path / "proxies.txt"
    f.write_text("1.2.3.4:8080\n")

    reloads = []
    async def fake_load(source, proxy_manager, **_):
        reloads.append(source)
        return 1

    monkeypatch.setattr("hls_hydra.proxy.watcher.load_free_proxies", fake_load, raising=False)

    mgr = MockProxyManager(sources=[str(f)])
    watcher = ProxyListWatcher()
    await watcher.seed([str(f)])

    # Mutate file content
    f.write_text("1.2.3.4:8080\n5.6.7.8:3128\n")

    result = await watcher.check_all(mgr)

    assert result == [str(f)]
    assert reloads == [str(f)]
    # Hash must be updated to new content
    assert watcher._hashes[str(f)] == _h("1.2.3.4:8080\n5.6.7.8:3128\n")


@pytest.mark.asyncio
async def test_second_check_after_reload_does_not_reload_again(tmp_path, monkeypatch):
    """After a reload the hash is updated; a second check with same content must not reload."""
    f = tmp_path / "proxies.txt"
    f.write_text("1.2.3.4:8080\n")

    reloads = []
    async def fake_load(source, proxy_manager, **_):
        reloads.append(source)
        return 1

    monkeypatch.setattr("hls_hydra.proxy.watcher.load_free_proxies", fake_load, raising=False)

    mgr = MockProxyManager(sources=[str(f)])
    watcher = ProxyListWatcher()
    await watcher.seed([str(f)])

    f.write_text("1.2.3.4:8080\n5.6.7.8:3128\n")
    await watcher.check_all(mgr)  # reload triggered
    assert len(reloads) == 1

    # Content unchanged since last check
    await watcher.check_all(mgr)
    assert len(reloads) == 1  # no second reload


# ── first-seen seed behaviour ─────────────────────────────────────────────────

@pytest.mark.asyncio
async def test_first_check_without_seed_does_not_reload(tmp_path, monkeypatch):
    """If seed() was never called, the first check just records the hash without reloading."""
    f = tmp_path / "proxies.txt"
    f.write_text("1.2.3.4:8080\n")

    reloads = []
    async def fake_load(source, proxy_manager, **_):
        reloads.append(source)
        return 1

    monkeypatch.setattr("hls_hydra.proxy.watcher.load_free_proxies", fake_load, raising=False)

    mgr = MockProxyManager(sources=[str(f)])
    watcher = ProxyListWatcher()
    # No seed() call
    result = await watcher.check_all(mgr)

    assert result == []
    assert reloads == []
    assert str(f) in watcher._hashes


# ── multiple sources ──────────────────────────────────────────────────────────

@pytest.mark.asyncio
async def test_multiple_sources_independent(tmp_path, monkeypatch):
    f1 = tmp_path / "a.txt"
    f2 = tmp_path / "b.txt"
    f1.write_text("1.1.1.1:80\n")
    f2.write_text("2.2.2.2:80\n")

    reloads = []
    async def fake_load(source, proxy_manager, **_):
        reloads.append(source)
        return 1

    monkeypatch.setattr("hls_hydra.proxy.watcher.load_free_proxies", fake_load, raising=False)

    mgr = MockProxyManager(sources=[str(f1), str(f2)])
    watcher = ProxyListWatcher()
    await watcher.seed([str(f1), str(f2)])

    # Only f1 changes
    f1.write_text("1.1.1.1:80\n3.3.3.3:443\n")

    result = await watcher.check_all(mgr)
    assert result == [str(f1)]
    assert reloads == [str(f1)]
