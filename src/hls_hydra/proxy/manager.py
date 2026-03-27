"""Global proxy pool with health scoring and lease management."""
from __future__ import annotations
import asyncio
import logging
import uuid
from datetime import datetime

import httpx

from hls_hydra.config import get_settings
from hls_hydra.db.repositories.proxy_repo import ProxyRepository
from hls_hydra.proxy.health import check_proxy, compute_health_score
from hls_hydra.proxy.models import ProxyConfig

logger = logging.getLogger(__name__)


class ProxyManager:
    def __init__(self, session_factory):
        self._session_factory = session_factory
        self._settings = get_settings()
        self._lock = asyncio.Lock()

    async def add_proxy(
        self,
        ip: str,
        port: int,
        proxy_type: str = "http",
        cloud_provider: str | None = None,
        cloud_instance_id: str | None = None,
        region: str | None = None,
    ):
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxy = await repo.create(
                ip=ip, port=port, proxy_type=proxy_type,
                cloud_provider=cloud_provider,
                cloud_instance_id=cloud_instance_id,
                region=region,
            )
            # repo.create() already commits; no need to commit again
            logger.info("Added proxy %s:%d (id=%s)", ip, port, proxy.id)
            return proxy

    async def get_proxy_urls(self, min_health: float = 0.3) -> list[str]:
        """Return proxy URLs for healthy proxies."""
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxies = await repo.get_all_active()
            return [
                f"http://{p.ip}:{p.port}"
                for p in sorted(proxies, key=lambda p: p.health, reverse=True)
                if p.health >= min_health
            ]

    async def report_success(self, proxy_id: uuid.UUID) -> None:
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxy = await repo.get(proxy_id)
            if proxy:
                new_score = compute_health_score(proxy.successes + 1, proxy.failures)
                await repo.record_success(proxy_id)
                await repo.update_health(proxy_id, new_score)

    async def report_failure(self, proxy_id: uuid.UUID) -> None:
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxy = await repo.get(proxy_id)
            if proxy:
                new_failures = proxy.failures + 1
                new_score = compute_health_score(proxy.successes, new_failures)
                await repo.record_failure(proxy_id)
                await repo.update_health(proxy_id, new_score)
                if new_failures >= self._settings.proxy_max_failures:
                    await repo.deactivate(proxy_id)
                    logger.warning("Proxy %s deactivated after %d failures", proxy_id, new_failures)

    async def health_check_loop(self) -> None:
        """Periodically health-check all active proxies. Run as background task."""
        while True:
            await asyncio.sleep(self._settings.proxy_health_check_interval)
            await self._run_health_checks()

    async def _run_health_checks(self) -> None:
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxies = await repo.get_all_active()

        tasks = []
        for proxy in proxies:
            proxy_url = f"http://{proxy.ip}:{proxy.port}"
            tasks.append(self._check_one(proxy.id, proxy_url))

        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)

    async def _check_one(self, proxy_id: uuid.UUID, proxy_url: str) -> None:
        ok = await check_proxy(proxy_url)
        if ok:
            await self.report_success(proxy_id)
        else:
            await self.report_failure(proxy_id)

    async def spawn_proxies(self, provider: str, count: int, region: str) -> list:
        """Spawn cloud proxies using the named provider."""
        from hls_hydra.proxy.spawner import SpawnerFactory
        spawner = SpawnerFactory.create(provider, self._settings)
        configs = await spawner.spawn(count, region)
        proxies = []
        for cfg in configs:
            proxy = await self.add_proxy(
                ip=cfg.ip, port=cfg.port, proxy_type=cfg.proxy_type,
                cloud_provider=provider,
                cloud_instance_id=cfg.cloud_instance_id,
                region=cfg.region,
            )
            proxies.append(proxy)
        return proxies
