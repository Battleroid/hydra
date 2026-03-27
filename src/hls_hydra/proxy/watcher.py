"""
Watches proxy list sources (files and URLs) for content changes.
When a source's content hash changes, triggers a graceful reload via ProxyManager.
"""
from __future__ import annotations

import hashlib
import logging
from pathlib import Path

import httpx

# Imported at module level so tests can monkeypatch it
from hls_hydra.proxy.free_list import load_free_proxies  # noqa: E402

logger = logging.getLogger(__name__)


async def _fetch_content(source: str) -> str | None:
    """Return raw text from a URL or local file path. Returns None on error."""
    try:
        if source.startswith("http://") or source.startswith("https://"):
            async with httpx.AsyncClient(timeout=30, follow_redirects=True) as client:
                resp = await client.get(source)
                resp.raise_for_status()
                return resp.text
        else:
            path = Path(source)
            return path.read_text() if path.exists() else None
    except Exception as exc:
        logger.warning("Watcher: could not fetch %s: %s", source, exc)
        return None


def _sha256(text: str) -> str:
    return hashlib.sha256(text.encode()).hexdigest()


class ProxyListWatcher:
    """
    Tracks SHA-256 content hashes for proxy list sources.

    Usage:
      watcher = ProxyListWatcher()
      await watcher.seed(sources)          # prime hashes at startup (no reload)
      await watcher.check_all(proxy_mgr)   # call on each scheduler tick
    """

    def __init__(self) -> None:
        self._hashes: dict[str, str] = {}

    async def seed(self, sources: list[str]) -> None:
        """
        Prime the hash store with the current content of each source so the
        first scheduled check doesn't trigger a spurious reload.
        """
        for source in sources:
            content = await _fetch_content(source)
            if content is not None:
                self._hashes[source] = _sha256(content)
                logger.debug("Watcher: seeded %s (hash %.8s…)", source, self._hashes[source])

    async def check_all(self, proxy_manager) -> list[str]:
        """
        Check every configured source for content changes.
        Reloads any that have changed.

        Returns list of sources that were reloaded.
        """
        settings = proxy_manager._settings
        sources = settings.proxy_free_list_sources
        reloaded: list[str] = []

        for source in sources:
            changed = await self._check_one(source, proxy_manager, settings)
            if changed:
                reloaded.append(source)

        return reloaded

    async def _check_one(self, source: str, proxy_manager, settings) -> bool:
        content = await _fetch_content(source)
        if content is None:
            return False

        new_hash = _sha256(content)
        old_hash = self._hashes.get(source)

        if old_hash is None:
            # First time we've seen this source — seed only, no reload
            self._hashes[source] = new_hash
            logger.debug("Watcher: first-seen %s (hash %.8s…)", source, new_hash)
            return False

        if new_hash == old_hash:
            return False

        logger.info(
            "Watcher: %s changed (%.8s… → %.8s…), reloading",
            source, old_hash, new_hash,
        )
        self._hashes[source] = new_hash

        # Graceful reload: add new entries; existing healthy proxies are untouched
        try:
            n = await load_free_proxies(
                source=source,
                proxy_manager=proxy_manager,
                check_before_add=settings.proxy_free_list_check_before_add,
            )
            logger.info("Watcher: reloaded %d proxy/proxies from %s", n, source)
        except Exception as exc:
            logger.warning("Watcher: reload failed for %s: %s", source, exc)

        return True
