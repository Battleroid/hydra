"""Background task scheduler using APScheduler."""
from __future__ import annotations
import logging

from apscheduler import AsyncScheduler
from apscheduler.triggers.interval import IntervalTrigger

logger = logging.getLogger(__name__)


class HydraScheduler:
    def __init__(self):
        self._scheduler = AsyncScheduler()
        self._jobs: dict[str, object] = {}

    def add_interval_job(self, func, seconds: int, job_id: str):
        self._jobs[job_id] = (func, seconds)

    async def start(self):
        await self._scheduler.__aenter__()
        for job_id, (func, seconds) in self._jobs.items():
            await self._scheduler.add_schedule(
                func,
                IntervalTrigger(seconds=seconds),
                id=job_id,
                conflict_policy="replace",
            )
        logger.info("Scheduler started")

    async def shutdown(self):
        try:
            await self._scheduler.__aexit__(None, None, None)
            logger.info("Scheduler stopped")
        except Exception:
            pass
