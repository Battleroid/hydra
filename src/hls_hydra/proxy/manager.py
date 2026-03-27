"""Global proxy pool with health scoring, lease management, and auto-spawning."""
from __future__ import annotations
import asyncio
import logging
import uuid

from hls_hydra.config import get_settings
from hls_hydra.db.repositories.proxy_repo import ProxyRepository
from hls_hydra.proxy.health import check_proxy, compute_health_score

logger = logging.getLogger(__name__)


class ProxyManager:
    def __init__(self, session_factory):
        self._session_factory = session_factory
        self._settings = get_settings()
        self._lock = asyncio.Lock()

    async def add_proxy(self, ip, port, proxy_type="http",
                        cloud_provider=None, cloud_instance_id=None, region=None):
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            proxy = await repo.create(ip=ip, port=port, proxy_type=proxy_type,
                                      cloud_provider=cloud_provider,
                                      cloud_instance_id=cloud_instance_id,
                                      region=region)
            logger.info("Added proxy %s:%d (id=%s)", ip, port, proxy.id)
            return proxy

    async def get(self, proxy_id: uuid.UUID):
        async with self._session_factory() as session:
            return await ProxyRepository(session).get(proxy_id)

    async def get_proxy_urls(self, min_health: float = 0.3) -> list[str]:
        """Return proxy URLs for healthy proxies, sorted best-first."""
        async with self._session_factory() as session:
            proxies = await ProxyRepository(session).get_all_active()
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
                    logger.warning("Proxy %s deactivated after %d failures",
                                   proxy_id, new_failures)

    async def health_check_loop(self) -> None:
        """Periodically health-check all active proxies. Run as a background task."""
        while True:
            await asyncio.sleep(self._settings.proxy_health_check_interval)
            await self._run_health_checks()

    async def _run_health_checks(self) -> None:
        async with self._session_factory() as session:
            proxies = await ProxyRepository(session).get_all_active()
        tasks = [self._check_one(p.id, f"http://{p.ip}:{p.port}") for p in proxies]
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

    async def auto_spawn_if_needed(self, reason: str = "") -> list:
        """
        Check if the healthy proxy pool is below proxy_auto_spawn_min_healthy and
        spawn cloud proxies automatically if proxy_auto_spawn_provider is configured.

        Returns newly spawned Proxy ORM objects (empty list if nothing was spawned).
        """
        settings = self._settings
        if not settings.proxy_auto_spawn_provider:
            return []

        async with self._session_factory() as session:
            active = await ProxyRepository(session).get_all_active()
        healthy = [p for p in active if p.health >= 0.3]

        if len(healthy) >= settings.proxy_auto_spawn_min_healthy:
            return []

        logger.info(
            "Auto-spawning %d proxy/proxies via %s (healthy=%d, min=%d%s)",
            settings.proxy_auto_spawn_count,
            settings.proxy_auto_spawn_provider,
            len(healthy),
            settings.proxy_auto_spawn_min_healthy,
            f", reason: {reason}" if reason else "",
        )
        try:
            spawned = await self.spawn_proxies(
                provider=settings.proxy_auto_spawn_provider,
                count=settings.proxy_auto_spawn_count,
                region=settings.proxy_auto_spawn_region,
            )
            logger.info("Auto-spawned %d proxy/proxies", len(spawned))
            return spawned
        except Exception as exc:
            logger.warning("Auto-spawn failed: %s", exc)
            return []

    async def teardown_auto_spawned(self, proxy_ids: list) -> None:
        """
        Destroy cloud VMs and deactivate DB records for auto-spawned proxies.
        Skipped if proxy_auto_teardown is False or no provider is configured.
        """
        if not self._settings.proxy_auto_teardown or not proxy_ids:
            return
        if not self._settings.proxy_auto_spawn_provider:
            return

        from hls_hydra.proxy.spawner import SpawnerFactory
        try:
            spawner = SpawnerFactory.create(
                self._settings.proxy_auto_spawn_provider, self._settings
            )
        except Exception as exc:
            logger.warning("Could not create spawner for teardown: %s", exc)
            return

        instance_ids = []
        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            for pid in proxy_ids:
                proxy = await repo.get(pid)
                if proxy and proxy.cloud_instance_id:
                    instance_ids.append(proxy.cloud_instance_id)
                if proxy:
                    await repo.deactivate(proxy.id)
            await session.commit()

        if instance_ids:
            try:
                await spawner.destroy(instance_ids)
                logger.info("Torn down %d auto-spawned proxy/proxies", len(instance_ids))
            except Exception as exc:
                logger.warning("Teardown error (instances may still be running): %s", exc)
