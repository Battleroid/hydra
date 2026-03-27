"""Per-segment and per-job progress tracking."""
from __future__ import annotations
import asyncio
import dataclasses
from datetime import datetime


@dataclasses.dataclass
class SegmentProgress:
    job_id: str
    segment_index: int
    total_segments: int
    bytes_downloaded: int = 0
    state: str = "pending"  # pending|downloading|done|failed
    proxy_used: str | None = None
    error: str | None = None


class ProgressTracker:
    """Thread-safe progress tracker for a single job."""

    def __init__(self, job_id: str, total_segments: int):
        self.job_id = job_id
        self.total_segments = total_segments
        self._done = 0
        self._failed = 0
        self._bytes = 0
        self._lock = asyncio.Lock()
        self._callbacks: list = []
        self.started_at = datetime.utcnow()

    def on_update(self, callback):
        self._callbacks.append(callback)
        return self

    async def record_done(self, index: int, bytes_downloaded: int = 0):
        async with self._lock:
            self._done += 1
            self._bytes += bytes_downloaded
        await self._notify(SegmentProgress(
            job_id=self.job_id, segment_index=index,
            total_segments=self.total_segments,
            bytes_downloaded=bytes_downloaded, state="done",
        ))

    async def record_failed(self, index: int, error: str = ""):
        async with self._lock:
            self._failed += 1
        await self._notify(SegmentProgress(
            job_id=self.job_id, segment_index=index,
            total_segments=self.total_segments,
            state="failed", error=error,
        ))

    async def _notify(self, progress: SegmentProgress):
        for cb in self._callbacks:
            try:
                if asyncio.iscoroutinefunction(cb):
                    await cb(progress)
                else:
                    cb(progress)
            except Exception:
                pass

    @property
    def done(self) -> int:
        return self._done

    @property
    def failed(self) -> int:
        return self._failed

    @property
    def total_bytes(self) -> int:
        return self._bytes

    @property
    def pct(self) -> float:
        if self.total_segments == 0:
            return 100.0
        return (self._done / self.total_segments) * 100
