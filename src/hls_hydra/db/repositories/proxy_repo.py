"""Async repository for Proxy and ProxyLease models."""
from __future__ import annotations

import uuid
from datetime import datetime
from typing import Any

from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.db.models import Proxy, ProxyLease


class ProxyRepo:
    """Async repository for Proxy and ProxyLease CRUD operations."""

    def __init__(self, session: AsyncSession) -> None:
        self._session = session

    async def create(
        self,
        ip: str,
        port: int,
        proxy_type: str = "http",
        cloud_provider: str | None = None,
        cloud_instance_id: str | None = None,
        region: str | None = None,
    ) -> Proxy:
        """Create a new proxy record."""
        proxy = Proxy(
            id=uuid.uuid4(),
            ip=ip,
            port=port,
            proxy_type=proxy_type,
            cloud_provider=cloud_provider,
            cloud_instance_id=cloud_instance_id,
            region=region,
            health=1.0,
            is_active=True,
            successes=0,
            failures=0,
            spawned_at=datetime.utcnow(),
        )
        self._session.add(proxy)
        await self._session.commit()
        await self._session.refresh(proxy)
        return proxy

    async def get_all_active(self) -> list[Proxy]:
        """Return all active proxies."""
        result = await self._session.execute(
            select(Proxy).where(Proxy.is_active == True).order_by(Proxy.health.desc())  # noqa: E712
        )
        return list(result.scalars().all())

    async def update_health(self, proxy_id: uuid.UUID, health: float) -> None:
        """Update the health score of a proxy (0.0 to 1.0)."""
        await self._session.execute(
            update(Proxy).where(Proxy.id == proxy_id).values(health=health)
        )
        await self._session.commit()

    async def record_success(self, proxy_id: uuid.UUID) -> None:
        """Increment the success counter for a proxy."""
        proxy = await self._session.get(Proxy, proxy_id)
        if proxy is not None:
            proxy.successes += 1
            await self._session.commit()

    async def record_failure(self, proxy_id: uuid.UUID) -> None:
        """Increment the failure counter for a proxy."""
        proxy = await self._session.get(Proxy, proxy_id)
        if proxy is not None:
            proxy.failures += 1
            await self._session.commit()

    async def deactivate(self, proxy_id: uuid.UUID) -> None:
        """Mark a proxy as inactive."""
        await self._session.execute(
            update(Proxy).where(Proxy.id == proxy_id).values(is_active=False)
        )
        await self._session.commit()

    async def create_lease(self, job_id: uuid.UUID, proxy_id: uuid.UUID) -> ProxyLease:
        """Create a proxy lease for a job."""
        lease = ProxyLease(
            job_id=job_id,
            proxy_id=proxy_id,
            leased_at=datetime.utcnow(),
        )
        self._session.add(lease)
        await self._session.commit()
        await self._session.refresh(lease)
        return lease

    async def release_leases(self, job_id: uuid.UUID) -> int:
        """Release all active leases for a job. Returns count of leases released."""
        result = await self._session.execute(
            select(ProxyLease).where(
                ProxyLease.job_id == job_id,
                ProxyLease.released_at == None,  # noqa: E711
            )
        )
        leases = list(result.scalars().all())
        now = datetime.utcnow()
        for lease in leases:
            lease.released_at = now
        await self._session.commit()
        return len(leases)

    async def get_active_leases(self, job_id: uuid.UUID) -> list[ProxyLease]:
        """Get all active (unreleased) leases for a job."""
        result = await self._session.execute(
            select(ProxyLease).where(
                ProxyLease.job_id == job_id,
                ProxyLease.released_at == None,  # noqa: E711
            )
        )
        return list(result.scalars().all())

    async def get(self, proxy_id: uuid.UUID) -> Proxy | None:
        """Fetch a single proxy by ID."""
        return await self._session.get(Proxy, proxy_id)


# Alias for use in proxy.manager / proxy.lease modules
ProxyRepository = ProxyRepo
