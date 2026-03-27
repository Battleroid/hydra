"""Per-segment and per-job progress tracking."""
from __future__ import annotations
import asyncio
import collections
import dataclasses
import time
from datetime import datetime


@dataclasses.dataclass
class SegmentProgress:
    job_id: str
    segment_index: int
    total_segments: int
    bytes_downloaded: int = 0
    state: str = "pending"         # pending|downloading|done|failed
    proxy_used: str | None = None
    error: str | None = None
    duration_seconds: float = 0.0  # wall time for this segment
    speed_bps: float = 0.0          # bytes/sec for this segment


class ProgressTracker:
    """Thread-safe progress tracker for a single job."""

    _WINDOW_SECONDS = 8.0  # sliding window for rate smoothing

    def __init__(self, job_id: str, total_segments: int):
        self.job_id = job_id
        self.total_segments = total_segments
        self._done = 0
        self._failed = 0
        self._bytes = 0
        self._lock = asyncio.Lock()
        self._callbacks: list = []
        self.started_at = datetime.utcnow()
        self._started_mono = time.monotonic()
        self._segment_starts: dict[int, float] = {}
        # Rolling window: deque of (monotonic_time, bytes_downloaded)
        self._speed_window: collections.deque = collections.deque()

    def on_update(self, callback):
        self._callbacks.append(callback)
        return self

    def record_downloading(self, index: int) -> None:
        """Mark the start time of a segment download (sync; dict write is GIL-safe)."""
        self._segment_starts[index] = time.monotonic()

    async def record_done(self, index: int, bytes_downloaded: int = 0):
        now = time.monotonic()
        started = self._segment_starts.pop(index, None)
        duration = (now - started) if started is not None else 0.0
        seg_speed = (bytes_downloaded / duration) if duration > 0 else 0.0

        async with self._lock:
            self._done += 1
            self._bytes += bytes_downloaded
            self._speed_window.append((now, bytes_downloaded))
            cutoff = now - self._WINDOW_SECONDS
            while self._speed_window and self._speed_window[0][0] < cutoff:
                self._speed_window.popleft()

        await self._notify(SegmentProgress(
            job_id=self.job_id, segment_index=index,
            total_segments=self.total_segments,
            bytes_downloaded=bytes_downloaded, state="done",
            duration_seconds=round(duration, 2),
            speed_bps=round(seg_speed),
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
    def elapsed_seconds(self) -> float:
        return time.monotonic() - self._started_mono

    @property
    def pct(self) -> float:
        if self.total_segments == 0:
            return 100.0
        return (self._done / self.total_segments) * 100

    @property
    def speed_bps(self) -> float:
        """Bytes/second over the rolling window; falls back to overall average."""
        win = self._speed_window
        if not win:
            return 0.0
        if len(win) >= 2:
            span = win[-1][0] - win[0][0]
            if span > 0:
                return sum(b for _, b in win) / span
        elapsed = self.elapsed_seconds
        return self._bytes / elapsed if elapsed > 0 else 0.0
