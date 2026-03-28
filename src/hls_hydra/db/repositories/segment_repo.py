"""Async repository for Segment model."""
from __future__ import annotations

import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from sqlalchemy import func, select, text, update
from sqlalchemy.dialects.sqlite import insert as sqlite_insert
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.db.models import Segment, SegmentState


@dataclass
class SegmentInfo:
    """Data transfer object for creating segments."""

    index: int
    url: str
    duration: float | None = None


class SegmentRepo:
    """Async repository for Segment CRUD operations."""

    def __init__(self, session: AsyncSession) -> None:
        self._session = session

    async def bulk_create(self, job_id: uuid.UUID, segments: list[SegmentInfo]) -> int:
        """Bulk insert segments using INSERT OR IGNORE for idempotency.

        Uses the unique constraint on (job_id, index) to avoid duplicates.
        Returns the number of rows actually inserted.
        """
        if not segments:
            return 0

        rows = [
            {
                "job_id": job_id,
                "index": seg.index,
                "url": seg.url,
                "state": SegmentState.PENDING.value,
                "duration": seg.duration,
                "retries": 0,
                "bytes_downloaded": 0,
            }
            for seg in segments
        ]

        # Use SQLite's INSERT OR IGNORE to skip duplicate (job_id, index) pairs
        stmt = sqlite_insert(Segment).values(rows).prefix_with("OR IGNORE")
        result = await self._session.execute(stmt)
        await self._session.commit()
        return result.rowcount if result.rowcount is not None else 0

    async def get_pending(self, job_id: uuid.UUID) -> list[Segment]:
        """Get all pending segments for a job."""
        result = await self._session.execute(
            select(Segment)
            .where(Segment.job_id == job_id, Segment.state == SegmentState.PENDING.value)
            .order_by(Segment.index)
        )
        return list(result.scalars().all())

    async def get_all(self, job_id: uuid.UUID) -> list[Segment]:
        """Get all segments for a job ordered by index."""
        result = await self._session.execute(
            select(Segment).where(Segment.job_id == job_id).order_by(Segment.index)
        )
        return list(result.scalars().all())

    async def update_state(
        self, segment_id: int, state: str, **kwargs: Any
    ) -> None:
        """Update the state of a segment and any additional fields."""
        values: dict[str, Any] = {"state": state, **kwargs}
        await self._session.execute(
            update(Segment).where(Segment.id == segment_id).values(**values)
        )
        await self._session.commit()

    async def reset_for_retry(self, job_id: uuid.UUID) -> int:
        """Reset all non-done segments for a job back to pending (for retry)."""
        result = await self._session.execute(
            update(Segment)
            .where(
                Segment.job_id == job_id,
                Segment.state != SegmentState.DONE.value,
            )
            .values(state=SegmentState.PENDING.value, retries=0)
        )
        await self._session.commit()
        return result.rowcount if result.rowcount is not None else 0

    async def reset_stale_segments(self) -> int:
        """Reset segments stuck in 'downloading' state back to 'pending'.

        Returns the number of segments reset.
        """
        result = await self._session.execute(
            update(Segment)
            .where(Segment.state == SegmentState.DOWNLOADING.value)
            .values(state=SegmentState.PENDING.value)
        )
        await self._session.commit()
        return result.rowcount if result.rowcount is not None else 0

    async def count_by_state(self, job_id: uuid.UUID) -> dict[str, int]:
        """Return counts of segments grouped by state for the given job."""
        result = await self._session.execute(
            select(Segment.state, func.count(Segment.id))
            .where(Segment.job_id == job_id)
            .group_by(Segment.state)
        )
        counts: dict[str, int] = {state.value: 0 for state in SegmentState}
        for state, count in result.all():
            counts[state] = count
        return counts

    async def mark_done_if_file_exists(self, job_id: uuid.UUID, base_path: Path) -> int:
        """Mark segments as done if their output file exists on disk.

        Checks each segment's file_path relative to base_path and marks
        those with existing files as DONE.

        Returns the number of segments marked done.
        """
        segments = await self.get_all(job_id)
        marked = 0
        for segment in segments:
            if segment.state == SegmentState.DONE.value:
                continue
            if segment.file_path is not None:
                full_path = Path(segment.file_path)
            else:
                # Derive expected path from index
                full_path = base_path / f"segment_{segment.index:06d}.ts"

            if full_path.exists():
                await self.update_state(
                    segment.id,
                    SegmentState.DONE.value,
                    file_path=str(full_path),
                )
                marked += 1
        return marked
