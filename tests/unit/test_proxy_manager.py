"""Unit tests for ProxyManager with in-memory SQLite."""
from __future__ import annotations

import uuid
from contextlib import asynccontextmanager
from unittest.mock import AsyncMock, patch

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


# ---------------------------------------------------------------------------
# Source preference tests
# ---------------------------------------------------------------------------

def _make_manager_with_settings(session_factory, overrides: dict):
    """Return a ProxyManager with specific settings overrides."""
    from hls_hydra.config import Settings
    settings = Settings(**overrides)
    mgr = ProxyManager(session_factory=session_factory)
    mgr._settings = settings
    return mgr


@pytest.mark.asyncio
async def test_free_first_skips_cloud_when_free_proxies_suffice(session_factory):
    """free_first: if free proxies bring the pool above minimum, cloud is never called."""
    mgr = _make_manager_with_settings(session_factory, {
        "proxy_auto_spawn_providers": ["digitalocean"],
        "proxy_auto_spawn_min_healthy": 1,
        "proxy_source_preference": "free_first",
        "proxy_free_list_sources": ["http://example.com/proxies.txt"],
        "proxy_free_list_check_before_add": False,
    })

    cloud_spawn = AsyncMock(return_value=[])
    mgr._do_cloud_spawn = cloud_spawn

    async def fake_refresh():
        # Simulate adding one healthy proxy to the DB
        await mgr.add_proxy(ip="1.2.3.4", port=8080)
        return 1

    mgr._refresh_free_proxies = fake_refresh

    result = await mgr.auto_spawn_if_needed()
    assert result == []
    cloud_spawn.assert_not_called()


@pytest.mark.asyncio
async def test_free_first_falls_through_to_cloud_when_free_insufficient(session_factory):
    """free_first: cloud is called if free proxies don't bring pool to minimum."""
    mgr = _make_manager_with_settings(session_factory, {
        "proxy_auto_spawn_providers": ["digitalocean"],
        "proxy_auto_spawn_min_healthy": 3,
        "proxy_source_preference": "free_first",
        "proxy_free_list_sources": ["http://example.com/proxies.txt"],
        "proxy_free_list_check_before_add": False,
        "proxy_budget_hard_limit": 0,
        "proxy_budget_soft_limit": 0,
    })

    cloud_spawn = AsyncMock(return_value=["fake-proxy"])
    mgr._do_cloud_spawn = cloud_spawn

    async def fake_refresh():
        await mgr.add_proxy(ip="1.2.3.4", port=8080)
        return 1  # only 1 added — still below min of 3

    mgr._refresh_free_proxies = fake_refresh

    await mgr.auto_spawn_if_needed()
    cloud_spawn.assert_called_once()


@pytest.mark.asyncio
async def test_cloud_first_skips_free_list(session_factory):
    """cloud_first: _refresh_free_proxies is never called."""
    mgr = _make_manager_with_settings(session_factory, {
        "proxy_auto_spawn_providers": ["aws"],
        "proxy_auto_spawn_min_healthy": 1,
        "proxy_source_preference": "cloud_first",
        "proxy_free_list_sources": ["http://example.com/proxies.txt"],
        "proxy_budget_hard_limit": 0,
        "proxy_budget_soft_limit": 0,
    })

    refresh = AsyncMock(return_value=1)
    mgr._refresh_free_proxies = refresh
    mgr._do_cloud_spawn = AsyncMock(return_value=["proxy"])

    await mgr.auto_spawn_if_needed()
    refresh.assert_not_called()
    mgr._do_cloud_spawn.assert_called_once()


@pytest.mark.asyncio
async def test_balanced_runs_both_concurrently(session_factory):
    """balanced: both _refresh_free_proxies and _do_cloud_spawn are called."""
    import asyncio as _asyncio

    mgr = _make_manager_with_settings(session_factory, {
        "proxy_auto_spawn_providers": ["gcp"],
        "proxy_auto_spawn_min_healthy": 1,
        "proxy_source_preference": "balanced",
        "proxy_free_list_sources": ["http://example.com/proxies.txt"],
        "proxy_budget_hard_limit": 0,
        "proxy_budget_soft_limit": 0,
    })

    call_order: list[str] = []

    async def fake_refresh():
        call_order.append("free")
        return 1

    async def fake_cloud(providers, settings, reason):
        call_order.append("cloud")
        return ["proxy"]

    mgr._refresh_free_proxies = fake_refresh
    mgr._do_cloud_spawn = fake_cloud

    result = await mgr.auto_spawn_if_needed()
    assert result == ["proxy"]
    assert set(call_order) == {"free", "cloud"}


@pytest.mark.asyncio
async def test_balanced_no_free_sources_uses_cloud_only(session_factory):
    """balanced with no free sources still falls through to cloud spawn."""
    mgr = _make_manager_with_settings(session_factory, {
        "proxy_auto_spawn_providers": ["aws"],
        "proxy_auto_spawn_min_healthy": 1,
        "proxy_source_preference": "balanced",
        # no free list configured
        "proxy_budget_hard_limit": 0,
        "proxy_budget_soft_limit": 0,
    })

    refresh = AsyncMock(return_value=0)
    mgr._refresh_free_proxies = refresh
    mgr._do_cloud_spawn = AsyncMock(return_value=["proxy"])

    await mgr.auto_spawn_if_needed()
    refresh.assert_not_called()
    mgr._do_cloud_spawn.assert_called_once()
