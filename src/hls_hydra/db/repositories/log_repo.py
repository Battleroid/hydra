"""Async repository for JobLog and GlobalEvent models."""
from __future__ import annotations

import uuid
from datetime import datetime

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.db.models import GlobalEvent, JobLog


class LogRepo:
    """Async repository for logging operations."""

    def __init__(self, session: AsyncSession) -> None:
        self._session = session

    async def add_job_log(self, job_id: uuid.UUID, level: str, msg: str) -> None:
        """Add a log entry for a specific job."""
        log = JobLog(
            job_id=job_id,
            level=level.upper(),
            msg=msg,
            ts=datetime.utcnow(),
        )
        self._session.add(log)
        await self._session.commit()

    async def get_job_logs(self, job_id: uuid.UUID, limit: int = 100) -> list[JobLog]:
        """Retrieve log entries for a job, most recent first."""
        result = await self._session.execute(
            select(JobLog)
            .where(JobLog.job_id == job_id)
            .order_by(JobLog.ts.desc())
            .limit(limit)
        )
        return list(result.scalars().all())

    async def add_global_event(self, level: str, msg: str) -> None:
        """Add a global system event."""
        event = GlobalEvent(
            level=level.upper(),
            msg=msg,
            ts=datetime.utcnow(),
        )
        self._session.add(event)
        await self._session.commit()

    async def get_global_events(self, limit: int = 100) -> list[GlobalEvent]:
        """Retrieve global events, most recent first."""
        result = await self._session.execute(
            select(GlobalEvent).order_by(GlobalEvent.ts.desc()).limit(limit)
        )
        return list(result.scalars().all())
