"""JobManager: create, start, pause, cancel jobs."""
from __future__ import annotations
import asyncio
import logging
import uuid
from pathlib import Path

from hls_hydra.config import get_settings
from hls_hydra.db.models import Job, JobStatus
from hls_hydra.db.repositories.job_repo import JobRepo
from hls_hydra.db.repositories.log_repo import LogRepo
from hls_hydra.job.runner import JobRunner
from hls_hydra.job.state import InvalidStateTransitionError, validate_job_transition

logger = logging.getLogger(__name__)


class JobManager:
    """
    Manages the lifecycle of all jobs.
    Holds a registry of running JobRunner tasks.
    """

    def __init__(self, session_factory, ws_broadcast=None, proxy_manager=None):
        self._session_factory = session_factory
        self._ws_broadcast = ws_broadcast  # optional async callable
        self._proxy_manager = proxy_manager  # optional; enables auto-spawn
        self._running: dict[uuid.UUID, asyncio.Task] = {}

    async def create_job(self, url: str, config: dict | None = None) -> Job:
        async with self._session_factory() as session:
            repo = JobRepo(session)
            job = await repo.create(url=url, config=config or {})
            await session.commit()
            logger.info("Created job %s for %s", job.id, url)
            await self._broadcast({
                "type": "job_created",
                "job_id": str(job.id),
                "url": url,
                "status": job.status,
                "created_at": job.created_at.isoformat() if job.created_at else None,
            })
            return job

    async def start_job(self, job_id: uuid.UUID) -> Job:
        async with self._session_factory() as session:
            repo = JobRepo(session)
            job = await repo.get(job_id)
            if job is None:
                raise ValueError(f"Job {job_id} not found")
            validate_job_transition(job.status, JobStatus.RUNNING)
            # Don't update status yet — runner will do it
        self._launch_runner(job_id)
        return job

    async def pause_job(self, job_id: uuid.UUID) -> None:
        task = self._running.get(job_id)
        if task and not task.done():
            task.cancel()
        async with self._session_factory() as session:
            repo = JobRepo(session)
            job = await repo.get(job_id)
            if job and job.status == JobStatus.RUNNING:
                await repo.update_status(job_id, JobStatus.PAUSED)
                await session.commit()
                await self._broadcast({
                    "type": "job_status",
                    "job_id": str(job_id),
                    "status": "paused",
                })

    async def cancel_job(self, job_id: uuid.UUID) -> None:
        await self.pause_job(job_id)
        async with self._session_factory() as session:
            repo = JobRepo(session)
            await repo.update_status(job_id, JobStatus.FAILED)
            await session.commit()
        await self._broadcast({
            "type": "job_status",
            "job_id": str(job_id),
            "status": "failed",
        })

    async def delete_job(self, job_id: uuid.UUID) -> bool:
        """Cancel any running task then delete the job record from the DB."""
        task = self._running.pop(job_id, None)
        if task and not task.done():
            task.cancel()
        async with self._session_factory() as session:
            result = await JobRepo(session).delete(job_id)
        await self._broadcast({
            "type": "job_deleted",
            "job_id": str(job_id),
        })
        return result

    async def get_job(self, job_id: uuid.UUID) -> Job | None:
        async with self._session_factory() as session:
            return await JobRepo(session).get(job_id)

    async def list_jobs(self, limit: int = 50, offset: int = 0, status: str | None = None) -> list[Job]:
        async with self._session_factory() as session:
            return await JobRepo(session).list(limit=limit, offset=offset, status=status)

    async def set_hidden(self, job_id: uuid.UUID, hidden: bool = True) -> None:
        """Toggle the hidden flag on a job."""
        async with self._session_factory() as session:
            await JobRepo(session).set_hidden(job_id, hidden)

    async def retry_job(self, job_id: uuid.UUID) -> Job:
        """Reset a failed or completed job and restart it from scratch."""
        async with self._session_factory() as session:
            repo = JobRepo(session)
            job = await repo.get(job_id)
            if job is None:
                raise ValueError(f"Job {job_id} not found")
            if job.status not in (JobStatus.FAILED.value, JobStatus.DONE.value):
                raise ValueError(f"Job {job_id} is {job.status}, can only retry failed or done jobs")
            from hls_hydra.db.repositories.segment_repo import SegmentRepo
            await SegmentRepo(session).reset_for_retry(job_id)
            job.error_msg = None
            job.ended_at = None
            job.hidden = False
            await repo.update_status(job_id, "pending")
            await session.commit()
            await session.refresh(job)
        self._launch_runner(job_id)
        return job

    def _launch_runner(self, job_id: uuid.UUID) -> None:
        runner = JobRunner(
            job_id=job_id,
            session_factory=self._session_factory,
            ws_broadcast=self._ws_broadcast,
            proxy_manager=self._proxy_manager,
        )
        task = asyncio.create_task(runner.run(), name=f"job-{job_id}")
        self._running[job_id] = task
        task.add_done_callback(lambda t: self._running.pop(job_id, None))

    async def on_startup(self) -> None:
        """Called at app startup: reset stale segments from previous crash."""
        async with self._session_factory() as session:
            from hls_hydra.db.repositories.segment_repo import SegmentRepo
            count = await SegmentRepo(session).reset_stale_segments()
            await session.commit()
            if count:
                logger.warning("Reset %d stale segments from previous crash", count)

    async def watchdog(self) -> None:
        """Periodic: fail orphaned running jobs; heartbeat healthy ones."""
        try:
            async with self._session_factory() as session:
                running_jobs = await JobRepo(session).list_by_status(
                    JobStatus.RUNNING.value, limit=100
                )

            for job in running_jobs:
                task = self._running.get(job.id)
                if task is None or task.done():
                    logger.warning(
                        "Watchdog: orphaned job %s (no live task) — marking failed", job.id
                    )
                    async with self._session_factory() as session:
                        repo = JobRepo(session)
                        await repo.set_error(
                            job.id,
                            "Job task disappeared unexpectedly; watchdog recovered it",
                        )
                        await repo.update_status(job.id, JobStatus.FAILED.value)
                        await session.commit()
                    await self._broadcast({
                        "type": "job_status",
                        "job_id": str(job.id),
                        "status": "failed",
                        "error": "Watchdog: orphaned job recovered",
                    })
                else:
                    # Healthy — emit heartbeat so UI stall timers reset
                    await self._broadcast({
                        "type": "job_health",
                        "job_id": str(job.id),
                        "status": "running",
                    })
        except Exception as exc:
            logger.warning("Watchdog error: %s", exc)

    async def _broadcast(self, event: dict) -> None:
        if self._ws_broadcast:
            try:
                await self._ws_broadcast(event)
            except Exception:
                pass
