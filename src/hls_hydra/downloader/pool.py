"""Worker pool for parallel segment downloads."""
from __future__ import annotations
import asyncio
import logging
import uuid
from pathlib import Path

from hls_hydra.db.models import Segment
from hls_hydra.db.repositories.segment_repo import SegmentRepo
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.downloader.worker import download_segment

logger = logging.getLogger(__name__)


class DownloadPool:
    """
    Manages a bounded pool of concurrent segment download coroutines.
    Feed segments via the queue; results tracked via ProgressTracker.
    """

    def __init__(
        self,
        *,
        job_id: uuid.UUID,
        concurrency: int,
        headers: dict[str, str],
        proxy_urls: list[str],
        timeout: int,
        max_retries: int,
        output_dir: Path,
        segment_repo: SegmentRepo,
        tracker: ProgressTracker,
    ):
        self.job_id = job_id
        self.concurrency = concurrency
        self.headers = headers
        self.proxy_urls = proxy_urls
        self.timeout = timeout
        self.max_retries = max_retries
        self.output_dir = output_dir
        self.segment_repo = segment_repo
        self.tracker = tracker
        self._semaphore = asyncio.Semaphore(concurrency)
        self._proxy_idx = 0

    def _next_proxy(self) -> str | None:
        if not self.proxy_urls:
            return None
        proxy = self.proxy_urls[self._proxy_idx % len(self.proxy_urls)]
        self._proxy_idx += 1
        return proxy

    async def run(self, segments: list[Segment]) -> tuple[int, int]:
        """
        Download all segments concurrently (bounded by semaphore).
        Returns (done_count, failed_count).
        """
        tasks = []
        for seg in segments:
            dest = self.output_dir / str(self.job_id) / "segs" / f"{seg.index:06d}.ts"
            task = asyncio.create_task(
                self._bounded_download(seg, dest)
            )
            tasks.append(task)

        results = await asyncio.gather(*tasks, return_exceptions=True)
        done = sum(1 for r in results if r is True)
        failed = sum(1 for r in results if r is not True)
        return done, failed

    async def _bounded_download(self, seg: Segment, dest: Path) -> bool:
        async with self._semaphore:
            return await download_segment(
                segment_id=seg.id,
                segment_index=seg.index,
                url=seg.url,
                dest_path=dest,
                headers=self.headers,
                proxy_url=self._next_proxy(),
                timeout=self.timeout,
                max_retries=self.max_retries,
                segment_repo=self.segment_repo,
                tracker=self.tracker,
            )
