"""Unit tests for ProxyManager with in-memory SQLite."""
from __future__ import annotations

import uuid
from contextlib import asynccontextmanager
from unittest.mock import patch

import pytest
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from hls_hydra.db.models import Base, Proxy
from hls_hydra.proxy.manager import ProxyManager


# ---------------------------------------------------------------------------
# Fixtures
# ---------------------------------------------------------------------------


@pytest.fixture
async def engine():
    eng = create_async_engine("sqlite+aiosqlite:///:memory:", echo=False)
    async with eng.begin() as conn:
        await conn.run_sync(Base.metadata.create_all)
    yield eng
    await eng.dispose()


@pytest.fixture
async def session_factory(engine):
    return async_sessionmaker(engine, expire_on_commit=False, class_=AsyncSession)


@pytest.fixture
async def manager(session_factory):
    """ProxyManager using in-memory SQLite session factory."""
    return ProxyManager(session_factory=session_factory)


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------


async def _get_proxy(session_factory, proxy_id: uuid.UUID) -> Proxy | None:
    async with session_factory() as session:
        return await session.get(Proxy, proxy_id)


# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_add_proxy_persists(manager, session_factory):
    """add_proxy() stores a proxy in DB and marks it as active."""
    proxy = await manager.add_proxy(ip="10.0.0.1", port=3128)

    fetched = await _get_proxy(session_factory, proxy.id)
    assert fetched is not None
    assert fetched.ip == "10.0.0.1"
    assert fetched.port == 3128
    assert fetched.is_active is True
    assert fetched.health == 1.0


@pytest.mark.asyncio
async def test_get_proxy_urls_sorted_by_health(manager, session_factory):
    """get_proxy_urls() returns URLs sorted highest health first."""
    p1 = await manager.add_proxy(ip="10.0.0.1", port=3128)
    p2 = await manager.add_proxy(ip="10.0.0.2", port=3128)
    p3 = await manager.add_proxy(ip="10.0.0.3", port=3128)

    # Directly set health scores
    async with session_factory() as session:
        proxy1 = await session.get(Proxy, p1.id)
        proxy2 = await session.get(Proxy, p2.id)
        proxy3 = await session.get(Proxy, p3.id)
        proxy1.health = 0.9
        proxy2.health = 0.5
        proxy3.health = 0.7
        await session.commit()

    urls = await manager.get_proxy_urls(min_health=0.0)
    assert len(urls) == 3
    # Should be sorted: 0.9, 0.7, 0.5
    assert urls[0] == "http://10.0.0.1:3128"
    assert urls[1] == "http://10.0.0.3:3128"
    assert urls[2] == "http://10.0.0.2:3128"


@pytest.mark.asyncio
async def test_get_proxy_urls_excludes_low_health(manager, session_factory):
    """Proxies with health < min_health (default 0.3) are excluded."""
    p1 = await manager.add_proxy(ip="10.0.0.1", port=3128)
    p2 = await manager.add_proxy(ip="10.0.0.2", port=3128)

    async with session_factory() as session:
        proxy1 = await session.get(Proxy, p1.id)
        proxy2 = await session.get(Proxy, p2.id)
        proxy1.health = 0.8
        proxy2.health = 0.1  # below threshold
        await session.commit()

    urls = await manager.get_proxy_urls(min_health=0.3)
    assert len(urls) == 1
    assert "10.0.0.1" in urls[0]


@pytest.mark.asyncio
async def test_report_failure_decrements_health(manager, session_factory):
    """report_failure() reduces the proxy health score."""
    proxy = await manager.add_proxy(ip="10.0.0.1", port=3128)
    initial_health = 1.0

    # Set initial counters (health=1.0, successes=5, failures=0)
    async with session_factory() as session:
        p = await session.get(Proxy, proxy.id)
        p.successes = 5
        p.failures = 0
        p.health = 1.0
        await session.commit()

    await manager.report_failure(proxy.id)

    fetched = await _get_proxy(session_factory, proxy.id)
    assert fetched is not None
    assert fetched.failures == 1
    assert fetched.health < initial_health


@pytest.mark.asyncio
async def test_report_failure_deactivates_after_max_failures(manager, session_factory):
    """Once failures >= proxy_max_failures, proxy is deactivated."""
    proxy = await manager.add_proxy(ip="10.0.0.1", port=3128)

    # proxy_max_failures defaults to 3 in settings
    # Pre-set failures to 2 (one away from threshold)
    async with session_factory() as session:
        p = await session.get(Proxy, proxy.id)
        p.failures = 2
        p.health = 0.5
        await session.commit()

    # This third failure should trigger deactivation
    await manager.report_failure(proxy.id)

    fetched = await _get_proxy(session_factory, proxy.id)
    assert fetched is not None
    assert fetched.failures == 3
    assert fetched.is_active is False
