"""Async repository for Job model."""
from __future__ import annotations

import uuid
from datetime import datetime
from typing import Any

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.db.models import Job, JobStatus


class JobRepo:
    """Async repository for Job CRUD operations."""

    def __init__(self, session: AsyncSession) -> None:
        self._session = session

    async def create(self, url: str, config: dict[str, Any] | None = None) -> Job:
        """Create a new job with status=pending."""
        job = Job(
            id=uuid.uuid4(),
            url=url,
            status=JobStatus.PENDING.value,
            config=config or {},
            created_at=datetime.utcnow(),
        )
        self._session.add(job)
        await self._session.commit()
        await self._session.refresh(job)
        return job

    async def get(self, job_id: uuid.UUID) -> Job | None:
        """Retrieve a job by ID."""
        result = await self._session.execute(select(Job).where(Job.id == job_id))
        return result.scalar_one_or_none()

    async def list(self, limit: int = 100, offset: int = 0, status: str | None = None) -> list[Job]:
        """List jobs with pagination, optionally filtered by status."""
        q = select(Job).order_by(Job.created_at.desc()).limit(limit).offset(offset)
        if status:
            q = q.where(Job.status == status)
        result = await self._session.execute(q)
        return list(result.scalars().all())

    async def update_status(
        self,
        job_id: uuid.UUID,
        status: str,
        **kwargs: Any,
    ) -> Job:
        """Update job status and set started_at/ended_at as appropriate."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")

        job.status = status

        # Auto-manage timestamps
        if status == JobStatus.RUNNING.value and job.started_at is None:
            job.started_at = datetime.utcnow()
        elif status in (JobStatus.DONE.value, JobStatus.FAILED.value):
            job.ended_at = datetime.utcnow()

        # Apply any extra keyword fields
        for key, value in kwargs.items():
            if hasattr(job, key):
                setattr(job, key, value)

        await self._session.commit()
        await self._session.refresh(job)
        return job

    async def delete(self, job_id: uuid.UUID) -> bool:
        """Delete a job by ID. Returns True if deleted, False if not found."""
        job = await self.get(job_id)
        if job is None:
            return False
        await self._session.delete(job)
        await self._session.commit()
        return True

    async def set_stream_info(
        self, job_id: uuid.UUID, stream_url: str, stream_format: str
    ) -> None:
        """Set the resolved stream URL and format."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.stream_url = stream_url
        job.stream_format = stream_format
        await self._session.commit()

    async def set_error(self, job_id: uuid.UUID, error_msg: str) -> None:
        """Set an error message on the job."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.error_msg = error_msg
        await self._session.commit()

    async def set_output(self, job_id: uuid.UUID, output_path: str) -> None:
        """Set the output file path."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.output_path = output_path
        await self._session.commit()

    async def list_by_status(self, status: str, limit: int = 100) -> list[Job]:
        """List jobs with a specific status."""
        result = await self._session.execute(
            select(Job).where(Job.status == status).order_by(Job.created_at.desc()).limit(limit)
        )
        return list(result.scalars().all())

    async def set_drm_protected(self, job_id: uuid.UUID) -> None:
        """Mark a job as DRM-protected."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.drm_protected = True
        await self._session.commit()

    async def set_hidden(self, job_id: uuid.UUID, hidden: bool = True) -> None:
        """Toggle the hidden flag (clear from downloads without deleting on disk)."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.hidden = hidden
        await self._session.commit()

    async def set_job_stats(
        self,
        job_id: uuid.UUID,
        *,
        total_segments: int = 0,
        segments_done: int = 0,
        total_bytes: int = 0,
        avg_speed_bps: int = 0,
        peak_speed_bps: int = 0,
    ) -> None:
        """Persist final download statistics on the job row."""
        job = await self.get(job_id)
        if job is None:
            raise ValueError(f"Job {job_id} not found")
        job.total_segments = total_segments
        job.segments_done = segments_done
        job.total_bytes = total_bytes
        job.avg_speed_bps = avg_speed_bps
        job.peak_speed_bps = peak_speed_bps
        await self._session.commit()
