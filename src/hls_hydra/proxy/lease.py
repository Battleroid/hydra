"""Proxy lease lifecycle management."""
from __future__ import annotations
import logging
import uuid

from hls_hydra.db.repositories.proxy_repo import ProxyRepo as ProxyRepository

logger = logging.getLogger(__name__)


class LeaseManager:
    def __init__(self, proxy_repo: ProxyRepository):
        self._repo = proxy_repo

    async def acquire(self, job_id: uuid.UUID, count: int = 1):
        """Lease the top-N healthiest proxies for a job."""
        proxies = await self._repo.get_all_active()
        proxies.sort(key=lambda p: p.health, reverse=True)
        selected = proxies[:count]
        leases = []
        for proxy in selected:
            lease = await self._repo.create_lease(job_id, proxy.id)
            leases.append(lease)
        return selected, leases

    async def release(self, job_id: uuid.UUID) -> int:
        return await self._repo.release_leases(job_id)
