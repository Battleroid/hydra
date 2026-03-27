"""Global proxy pool with health scoring, lease management, and auto-spawning."""
from __future__ import annotations
import asyncio
import logging
import uuid

from hls_hydra.config import get_settings
from hls_hydra.db.repositories.proxy_repo import ProxyRepository
from hls_hydra.proxy.health import check_proxy, compute_health_score
from hls_hydra.proxy.strategies import make_strategy

logger = logging.getLogger(__name__)


class ProxyBudgetExceededError(Exception):
    """Raised when the hard proxy budget limit has been reached."""


class ProxyManager:
    def __init__(self, session_factory):
        self._session_factory = session_factory
        self._settings = get_settings()
        self._lock = asyncio.Lock()
        self._strategy = make_strategy(self._settings.proxy_spawn_strategy)
        # Track per-provider active spawn counts in memory for strategy decisions
        self._provider_usage: dict[str, int] = {}

    # ------------------------------------------------------------------
    # Basic CRUD
    # ------------------------------------------------------------------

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

    # ------------------------------------------------------------------
    # Health reporting
    # ------------------------------------------------------------------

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

    # ------------------------------------------------------------------
    # Health check loop
    # ------------------------------------------------------------------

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

    # ------------------------------------------------------------------
    # Cloud spawning
    # ------------------------------------------------------------------

    async def _count_active_cloud_proxies(self) -> int:
        """Count cloud-spawned proxies that are currently active."""
        async with self._session_factory() as session:
            proxies = await ProxyRepository(session).get_all_active()
        return sum(1 for p in proxies if p.cloud_provider is not None)

    async def _count_per_provider(self) -> dict[str, int]:
        """Count active cloud proxies grouped by provider."""
        async with self._session_factory() as session:
            proxies = await ProxyRepository(session).get_all_active()
        counts: dict[str, int] = {}
        for p in proxies:
            if p.cloud_provider:
                counts[p.cloud_provider] = counts.get(p.cloud_provider, 0) + 1
        return counts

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
        Check the healthy proxy pool and spawn cloud proxies if below the minimum.

        Decision order:
        1. If no providers configured — skip.
        2. Check free proxy sources first; if they bring pool above minimum — skip cloud.
        3. Enforce hard budget limit; raise ProxyBudgetExceededError if hit.
        4. Warn (log) at soft budget limit but continue.
        5. Use the configured strategy to pick which provider to spawn from.

        Returns newly spawned Proxy ORM objects (empty list if nothing was spawned).
        """
        settings = self._settings
        providers = settings.proxy_auto_spawn_providers
        if not providers:
            return []

        async with self._lock:
            async with self._session_factory() as session:
                active = await ProxyRepository(session).get_all_active()
            healthy = [p for p in active if p.health >= 0.3]

            if len(healthy) >= settings.proxy_auto_spawn_min_healthy:
                return []

            # Try free proxies first before touching cloud budget
            if settings.proxy_free_list_url or settings.proxy_free_list_file:
                added = await self._refresh_free_proxies()
                if added > 0:
                    # Re-check healthy count
                    async with self._session_factory() as session:
                        active = await ProxyRepository(session).get_all_active()
                    healthy = [p for p in active if p.health >= 0.3]
                    if len(healthy) >= settings.proxy_auto_spawn_min_healthy:
                        return []

            # Budget checks
            cloud_count = await self._count_active_cloud_proxies()
            hard = settings.proxy_budget_hard_limit
            soft = settings.proxy_budget_soft_limit

            if hard > 0 and cloud_count >= hard:
                logger.error(
                    "Hard proxy budget reached (%d/%d). Not spawning more cloud proxies.",
                    cloud_count, hard,
                )
                raise ProxyBudgetExceededError(
                    f"Hard proxy budget of {hard} reached (active cloud proxies: {cloud_count})"
                )

            if soft > 0 and cloud_count >= soft:
                logger.warning(
                    "Soft proxy budget reached (%d/%d cloud proxies active). "
                    "Spawning anyway but consider raising proxy_budget_soft_limit.",
                    cloud_count, soft,
                )

            # Pick provider using configured strategy
            per_provider = await self._count_per_provider()
            provider = self._strategy.pick(providers, per_provider)

            logger.info(
                "Auto-spawning %d proxy/proxies via %s "
                "(strategy=%s, healthy=%d, min=%d, cloud_active=%d%s)",
                settings.proxy_auto_spawn_count,
                provider,
                settings.proxy_spawn_strategy,
                len(healthy),
                settings.proxy_auto_spawn_min_healthy,
                cloud_count,
                f", reason: {reason}" if reason else "",
            )
            try:
                spawned = await self.spawn_proxies(
                    provider=provider,
                    count=settings.proxy_auto_spawn_count,
                    region=settings.proxy_auto_spawn_region,
                )
                logger.info("Auto-spawned %d proxy/proxies via %s", len(spawned), provider)
                return spawned
            except Exception as exc:
                logger.warning("Auto-spawn via %s failed: %s", provider, exc)
                return []

    async def teardown_auto_spawned(self, proxy_ids: list) -> None:
        """
        Destroy cloud VMs and deactivate DB records for auto-spawned proxies.
        Skipped if proxy_auto_teardown is False or no providers are configured.
        """
        settings = self._settings
        if not settings.proxy_auto_teardown or not proxy_ids:
            return
        if not settings.proxy_auto_spawn_providers:
            return

        async with self._session_factory() as session:
            repo = ProxyRepository(session)
            # Group instance IDs by provider for correct spawner
            provider_instances: dict[str, list[str]] = {}
            for pid in proxy_ids:
                proxy = await repo.get(pid)
                if proxy and proxy.cloud_provider and proxy.cloud_instance_id:
                    provider_instances.setdefault(proxy.cloud_provider, []).append(
                        proxy.cloud_instance_id
                    )
                if proxy:
                    await repo.deactivate(proxy.id)
            await session.commit()

        from hls_hydra.proxy.spawner import SpawnerFactory
        for provider, instance_ids in provider_instances.items():
            try:
                spawner = SpawnerFactory.create(provider, settings)
                await spawner.destroy(instance_ids)
                logger.info(
                    "Torn down %d auto-spawned proxy/proxies (provider=%s)",
                    len(instance_ids), provider,
                )
            except Exception as exc:
                logger.warning(
                    "Teardown error for provider %s (instances may still be running): %s",
                    provider, exc,
                )

    # ------------------------------------------------------------------
    # Free proxy list
    # ------------------------------------------------------------------

    async def _refresh_free_proxies(self) -> int:
        """Load free proxies from configured URL or file. Returns count added."""
        from hls_hydra.proxy.free_list import load_free_proxies

        settings = self._settings
        total = 0
        for source in filter(None, [settings.proxy_free_list_url,
                                     str(settings.proxy_free_list_file) if settings.proxy_free_list_file else None]):
            try:
                n = await load_free_proxies(
                    source=source,
                    proxy_manager=self,
                    check_before_add=settings.proxy_free_list_check_before_add,
                )
                total += n
            except Exception as exc:
                logger.warning("Failed to load free proxies from %s: %s", source, exc)
        return total

    async def load_free_proxies_now(self) -> int:
        """
        Public method: trigger an immediate free-proxy refresh.
        Returns the number of proxies added.
        """
        return await self._refresh_free_proxies()
