"""Tests for the JobManager."""
from __future__ import annotations

import asyncio
import uuid
from contextlib import asynccontextmanager
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from hls_hydra.db.models import Base, Job, JobStatus
from hls_hydra.db.repositories.job_repo import JobRepo
from hls_hydra.job.manager import JobManager
from hls_hydra.job.state import InvalidStateTransitionError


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
    return JobManager(session_factory=session_factory)


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------


async def _create_job_with_status(session_factory, url: str, status: str) -> Job:
    """Helper: create a job and force it to a specific status."""
    async with session_factory() as session:
        repo = JobRepo(session)
        job = await repo.create(url=url)
        # Force status directly
        job.status = status
        await session.commit()
        await session.refresh(job)
        return job


# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_create_job_returns_job(manager):
    """create_job(url) → job with status=pending."""
    job = await manager.create_job(url="https://example.com/video")
    assert job is not None
    assert job.url == "https://example.com/video"
    assert job.status == JobStatus.PENDING.value
    assert job.id is not None


@pytest.mark.asyncio
async def test_start_job_launches_runner(manager, session_factory):
    """start_job(id) → task in _running dict."""
    # Create a pending job
    job = await manager.create_job(url="https://example.com/video2")

    # Mock JobRunner.run to avoid actual execution
    async def fake_run(self):
        # Simulate a long-running task that can be cancelled
        await asyncio.sleep(10)

    with patch("hls_hydra.job.manager.JobRunner.run", fake_run):
        returned_job = await manager.start_job(job.id)

    assert returned_job.id == job.id
    assert job.id in manager._running
    task = manager._running[job.id]
    assert isinstance(task, asyncio.Task)
    assert not task.done()

    # Clean up
    task.cancel()
    try:
        await task
    except (asyncio.CancelledError, Exception):
        pass


@pytest.mark.asyncio
async def test_start_invalid_transition_raises(manager, session_factory):
    """Job already done → start raises InvalidStateTransitionError."""
    job = await _create_job_with_status(
        session_factory, "https://example.com/video3", JobStatus.DONE.value
    )

    with pytest.raises(InvalidStateTransitionError):
        await manager.start_job(job.id)


@pytest.mark.asyncio
async def test_cancel_job_cancels_task(manager, session_factory):
    """Running task → cancel_job → task cancelled."""
    job = await manager.create_job(url="https://example.com/video4")

    # Start the runner with a fake implementation that sleeps
    async def fake_run(self):
        await asyncio.sleep(60)

    with patch("hls_hydra.job.manager.JobRunner.run", fake_run):
        await manager.start_job(job.id)

    task = manager._running.get(job.id)
    assert task is not None
    assert not task.done()

    # First set the job to RUNNING status in the DB so pause_job can transition it
    async with session_factory() as session:
        repo = JobRepo(session)
        j = await repo.get(job.id)
        j.status = JobStatus.RUNNING.value
        await session.commit()

    await manager.cancel_job(job.id)

    # Give the event loop a moment to process the cancellation
    await asyncio.sleep(0)

    assert task.cancelled() or task.done()
