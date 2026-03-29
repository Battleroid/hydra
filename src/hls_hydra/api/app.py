"""FastAPI application factory."""
from __future__ import annotations
import logging
import uuid

from fastapi import FastAPI, WebSocket, WebSocketDisconnect

from hls_hydra.api import deps
from hls_hydra.api.middleware import add_middleware
from hls_hydra.api.routers import jobs, proxies, segments, settings, system
from hls_hydra.api.routers.settings import apply_runtime_overrides
from hls_hydra.api.ws.manager import ws_manager
from hls_hydra.config import get_settings
from hls_hydra.db.engine import add_missing_columns, make_engine, make_session_factory
from hls_hydra.db.models import Base
from hls_hydra.job.manager import JobManager
from hls_hydra.job.scheduler import HydraScheduler
from hls_hydra.logging_setup import configure_logging
from hls_hydra.proxy.manager import ProxyManager

logger = logging.getLogger(__name__)


async def _bootstrap_proxies(proxy_mgr, settings) -> None:
    """Load free proxies at startup then seed the watcher. Background task."""
    from hls_hydra.proxy.free_list import load_free_proxies
    for source in settings.proxy_free_list_sources:
        try:
            n = await load_free_proxies(
                source=source,
                proxy_manager=proxy_mgr,
                check_before_add=settings.proxy_free_list_check_before_add,
            )
            logger.info("Bootstrap: loaded %d proxy/proxies from %s", n, source)
        except Exception as exc:
            logger.warning("Bootstrap: failed to load proxies from %s: %s", source, exc)
    # Seed watcher hashes AFTER loading so the first check doesn't re-trigger a reload
    await proxy_mgr.seed_watcher()


def create_app() -> FastAPI:
    configure_logging()
    cfg = get_settings()

    app = FastAPI(
        title="HLS Hydra",
        description="Non-DRM media ripper — submit a page URL, get the video.",
        version="0.1.0",
    )

    add_middleware(app)

    # Include routers
    app.include_router(jobs.router, prefix="/api/v1")
    app.include_router(segments.router, prefix="/api/v1")
    app.include_router(proxies.router, prefix="/api/v1")
    app.include_router(settings.router, prefix="/api/v1")
    app.include_router(system.router, prefix="/api/v1")

    # WebSocket endpoint
    @app.websocket("/ws/events")
    async def ws_events(websocket: WebSocket):
        cid = await ws_manager.connect(websocket)
        try:
            while True:
                # Keep alive — client can send pings
                await websocket.receive_text()
        except WebSocketDisconnect:
            ws_manager.disconnect(cid)

    # Startup
    @app.on_event("startup")
    async def startup():
        engine = make_engine(cfg.database_url)
        # Create tables if not using alembic
        async with engine.begin() as conn:
            await conn.run_sync(Base.metadata.create_all)
        # Add any new columns to existing databases
        await add_missing_columns(engine)

        session_factory = make_session_factory(engine)
        deps.set_session_factory(session_factory)

        proxy_mgr = ProxyManager(session_factory=session_factory)
        deps.set_proxy_manager(proxy_mgr)

        # Restore any settings changed at runtime in a previous session
        apply_runtime_overrides()

        job_mgr = JobManager(
            session_factory=session_factory,
            ws_broadcast=ws_manager.broadcast,
            proxy_manager=proxy_mgr,
        )
        await job_mgr.on_startup()
        deps.set_job_manager(job_mgr)

        # Start background health check scheduler
        scheduler = HydraScheduler()
        scheduler.add_interval_job(
            proxy_mgr._run_health_checks,
            seconds=cfg.proxy_health_check_interval,
            job_id="proxy_health_check",
        )
        if cfg.proxy_free_list_sources and cfg.proxy_free_list_watch_interval > 0:
            scheduler.add_interval_job(
                proxy_mgr.run_watcher,
                seconds=cfg.proxy_free_list_watch_interval,
                job_id="proxy_list_watcher",
            )
        scheduler.add_interval_job(
            job_mgr.watchdog,
            seconds=cfg.job_watchdog_interval_seconds,
            job_id="job_watchdog",
        )
        await scheduler.start()
        app.state.scheduler = scheduler
        app.state.engine = engine

        # Bootstrap proxy pool from configured free list (non-blocking)
        if cfg.proxy_free_list_sources:
            import asyncio as _asyncio
            _asyncio.create_task(
                _bootstrap_proxies(proxy_mgr, cfg),
                name="proxy_bootstrap",
            )

        logger.info("HLS Hydra started on %s:%d", cfg.api_host, cfg.api_port)

    @app.on_event("shutdown")
    async def shutdown():
        if hasattr(app.state, "scheduler"):
            await app.state.scheduler.shutdown()
        if hasattr(app.state, "engine"):
            await app.state.engine.dispose()

    # Mount dashboard last (catches all unmatched routes)
    from hls_hydra.dashboard.router import mount_dashboard
    mount_dashboard(app)

    return app
