"""
Free/public proxy list loader.

Loads proxies from a URL or local file (one ip:port per line),
bulk-inserts them into the pool, and health-checks them concurrently.
Supports periodic refresh.
"""
from __future__ import annotations

import asyncio
import logging
import re
from pathlib import Path

import httpx

from hls_hydra.proxy.health import check_proxy  # noqa: F401 – re-exported for monkeypatching

logger = logging.getLogger(__name__)

# Matches "1.2.3.4:8080" optionally preceded by "http://" or "socks5://"
_PROXY_RE = re.compile(
    r"(?:(?P<scheme>https?|socks[45])://)?(?P<ip>\d{1,3}(?:\.\d{1,3}){3}):(?P<port>\d{2,5})"
)


def _parse_lines(text: str) -> list[tuple[str, int, str]]:
    """Return list of (ip, port, proxy_type) from raw text."""
    results = []
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        m = _PROXY_RE.search(line)
        if m:
            ip = m.group("ip")
            port = int(m.group("port"))
            scheme = m.group("scheme") or "http"
            proxy_type = "socks5" if "socks" in scheme else "http"
            if 1 <= port <= 65535:
                results.append((ip, port, proxy_type))
    return results


async def fetch_proxy_list(source: str) -> list[tuple[str, int, str]]:
    """
    Fetch and parse a proxy list from a URL or local file path.
    Returns list of (ip, port, proxy_type).
    """
    if source.startswith("http://") or source.startswith("https://"):
        async with httpx.AsyncClient(timeout=30, follow_redirects=True) as client:
            resp = await client.get(source)
            resp.raise_for_status()
            text = resp.text
    else:
        path = Path(source)
        if not path.exists():
            raise FileNotFoundError(f"Proxy list file not found: {source}")
        text = path.read_text()

    entries = _parse_lines(text)
    logger.info("Parsed %d proxy entries from %s", len(entries), source)
    return entries


async def load_free_proxies(
    source: str,
    proxy_manager,
    *,
    concurrency: int = 20,
    check_before_add: bool = True,
) -> int:
    """
    Fetch a proxy list, optionally health-check each entry concurrently,
    and add passing proxies to the pool.

    Args:
        source:         URL or file path of the proxy list.
        proxy_manager:  ProxyManager instance.
        concurrency:    Max concurrent health checks.
        check_before_add: If True, only add proxies that pass a live check.

    Returns:
        Number of proxies successfully added.
    """
    entries = await fetch_proxy_list(source)
    if not entries:
        return 0

    if not check_before_add:
        # Bulk-add without checking — fast but many may be dead
        count = 0
        for ip, port, proxy_type in entries:
            try:
                await proxy_manager.add_proxy(ip=ip, port=port, proxy_type=proxy_type)
                count += 1
            except Exception:
                pass
        logger.info("Loaded %d free proxies (unchecked) from %s", count, source)
        return count

    # Health-check concurrently, add survivors
    sem = asyncio.Semaphore(concurrency)
    added = 0
    lock = asyncio.Lock()

    async def _check_and_add(ip: str, port: int, proxy_type: str):
        nonlocal added
        proxy_url = f"{proxy_type}://{ip}:{port}"
        async with sem:
            ok = await check_proxy(proxy_url, timeout=8)
        if ok:
            try:
                await proxy_manager.add_proxy(ip=ip, port=port, proxy_type=proxy_type)
                async with lock:
                    added += 1
            except Exception as exc:
                logger.debug("Failed to add proxy %s:%d: %s", ip, port, exc)

    tasks = [_check_and_add(ip, port, pt) for ip, port, pt in entries]
    await asyncio.gather(*tasks, return_exceptions=True)
    logger.info(
        "Loaded %d/%d free proxies (health-checked) from %s",
        added, len(entries), source,
    )
    return added
