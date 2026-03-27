"""Tests for SegmentRepo using in-memory SQLite."""
from __future__ import annotations

import uuid

import pytest
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.db.models import Job, JobStatus, SegmentState
from hls_hydra.db.repositories.segment_repo import SegmentInfo, SegmentRepo


async def _create_test_job(session: AsyncSession) -> Job:
    """Helper to create a minimal job record for testing."""
    job = Job(
        id=uuid.uuid4(),
        url="https://example.com/stream.m3u8",
        status=JobStatus.PENDING.value,
        config={},
    )
    session.add(job)
    await session.commit()
    await session.refresh(job)
    return job


class TestBulkCreate:
    """Test SegmentRepo.bulk_create."""

    async def test_bulk_create(self, session: AsyncSession):
        """Creates the expected number of segments."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [
            SegmentInfo(index=0, url="https://example.com/seg0.ts", duration=6.0),
            SegmentInfo(index=1, url="https://example.com/seg1.ts", duration=6.0),
            SegmentInfo(index=2, url="https://example.com/seg2.ts", duration=3.5),
        ]
        count = await repo.bulk_create(job.id, segments)
        assert count == 3

        all_segs = await repo.get_all(job.id)
        assert len(all_segs) == 3
        assert all_segs[0].index == 0
        assert all_segs[1].index == 1
        assert all_segs[2].index == 2
        # All should start as pending
        for seg in all_segs:
            assert seg.state == SegmentState.PENDING.value

    async def test_bulk_create_idempotent(self, session: AsyncSession):
        """Calling bulk_create twice with same segments does not duplicate."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [
            SegmentInfo(index=0, url="https://example.com/seg0.ts"),
            SegmentInfo(index=1, url="https://example.com/seg1.ts"),
        ]

        count1 = await repo.bulk_create(job.id, segments)
        count2 = await repo.bulk_create(job.id, segments)

        # Second call should insert 0 rows (all duplicates)
        assert count1 == 2
        assert count2 == 0

        # Only 2 total segments in the DB
        all_segs = await repo.get_all(job.id)
        assert len(all_segs) == 2

    async def test_bulk_create_empty(self, session: AsyncSession):
        """Calling with an empty list returns 0."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)
        count = await repo.bulk_create(job.id, [])
        assert count == 0


class TestResetStaleSegments:
    """Test SegmentRepo.reset_stale_segments."""

    async def test_reset_stale_segments(self, session: AsyncSession):
        """Segments in 'downloading' state are reset to 'pending'."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [
            SegmentInfo(index=0, url="https://example.com/seg0.ts"),
            SegmentInfo(index=1, url="https://example.com/seg1.ts"),
            SegmentInfo(index=2, url="https://example.com/seg2.ts"),
        ]
        await repo.bulk_create(job.id, segments)

        all_segs = await repo.get_all(job.id)
        # Mark seg0 and seg1 as downloading, seg2 stays pending
        await repo.update_state(all_segs[0].id, SegmentState.DOWNLOADING.value)
        await repo.update_state(all_segs[1].id, SegmentState.DOWNLOADING.value)

        reset_count = await repo.reset_stale_segments()
        assert reset_count == 2

        # All three should now be pending
        updated_segs = await repo.get_all(job.id)
        for seg in updated_segs:
            assert seg.state == SegmentState.PENDING.value

    async def test_done_segments_untouched_by_reset(self, session: AsyncSession):
        """Segments in 'done' state are NOT reset."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [
            SegmentInfo(index=0, url="https://example.com/seg0.ts"),
            SegmentInfo(index=1, url="https://example.com/seg1.ts"),
        ]
        await repo.bulk_create(job.id, segments)

        all_segs = await repo.get_all(job.id)
        # Mark seg0 as done, seg1 as downloading
        await repo.update_state(all_segs[0].id, SegmentState.DONE.value)
        await repo.update_state(all_segs[1].id, SegmentState.DOWNLOADING.value)

        reset_count = await repo.reset_stale_segments()
        assert reset_count == 1

        updated_segs = await repo.get_all(job.id)
        states = {seg.index: seg.state for seg in updated_segs}
        assert states[0] == SegmentState.DONE.value
        assert states[1] == SegmentState.PENDING.value

    async def test_reset_no_stale_segments(self, session: AsyncSession):
        """Returns 0 when no segments are in downloading state."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [SegmentInfo(index=0, url="https://example.com/seg0.ts")]
        await repo.bulk_create(job.id, segments)

        reset_count = await repo.reset_stale_segments()
        assert reset_count == 0


class TestCountByState:
    """Test SegmentRepo.count_by_state."""

    async def test_count_by_state(self, session: AsyncSession):
        """Returns correct counts per state."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        segments = [SegmentInfo(index=i, url=f"https://example.com/seg{i}.ts") for i in range(5)]
        await repo.bulk_create(job.id, segments)

        all_segs = await repo.get_all(job.id)
        # Set different states
        await repo.update_state(all_segs[0].id, SegmentState.DONE.value)
        await repo.update_state(all_segs[1].id, SegmentState.DONE.value)
        await repo.update_state(all_segs[2].id, SegmentState.DOWNLOADING.value)
        await repo.update_state(all_segs[3].id, SegmentState.FAILED.value)
        # all_segs[4] stays PENDING

        counts = await repo.count_by_state(job.id)

        assert counts[SegmentState.DONE.value] == 2
        assert counts[SegmentState.DOWNLOADING.value] == 1
        assert counts[SegmentState.FAILED.value] == 1
        assert counts[SegmentState.PENDING.value] == 1
        assert counts[SegmentState.SKIPPED.value] == 0

    async def test_count_by_state_empty_job(self, session: AsyncSession):
        """Returns zero counts for a job with no segments."""
        job = await _create_test_job(session)
        repo = SegmentRepo(session)

        counts = await repo.count_by_state(job.id)
        for state in SegmentState:
            assert counts[state.value] == 0
