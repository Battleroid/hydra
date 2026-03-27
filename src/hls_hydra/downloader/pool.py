"""Worker pool for parallel segment downloads with per-proxy rotation."""
from __future__ import annotations
import asyncio
import logging
import uuid
from pathlib import Path
from urllib.parse import parse_qs, urlparse

from hls_hydra.db.models import Segment
from hls_hydra.db.repositories.segment_repo import SegmentRepo
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.downloader.worker import download_segment

logger = logging.getLogger(__name__)


def _seg_ext(url: str) -> str:
    """Guess file extension from URL mime query param or path suffix."""
    try:
        qs = parse_qs(urlparse(url).query)
        mime = (qs.get("mime") or [""])[0].lower()
        if "mp4" in mime:
            return "mp4"
        if "webm" in mime:
            return "webm"
        path = urlparse(url).path
        for ext in (".mp4", ".webm", ".m4v", ".m4a", ".ts"):
            if path.endswith(ext):
                return ext.lstrip(".")
    except Exception:
        pass
    return "ts"


class DownloadPool:
    """
    Manages a bounded pool of concurrent segment downloads.

    Each concurrent worker slot cycles through the proxy list independently.
    When a segment download fails, the next retry automatically uses the next
    proxy in the pool, distributing load and routing around rate-limited proxies.

    Effective concurrency is capped at the number of available proxies so that
    every concurrent download has a distinct proxy where possible.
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
        verify_ssl: bool = True,
    ):
        self.job_id = job_id
        self.headers = headers
        self.proxy_urls = proxy_urls
        self.timeout = timeout
        self.max_retries = max_retries
        self.output_dir = output_dir
        self.segment_repo = segment_repo
        self.tracker = tracker
        self.verify_ssl = verify_ssl

        # Cap concurrency to proxy count so each slot has a unique proxy.
        # When no proxies are configured, use full concurrency (direct download).
        self.concurrency = (
            min(concurrency, len(proxy_urls)) if proxy_urls else concurrency
        )
        self._semaphore = asyncio.Semaphore(self.concurrency)
        self._proxy_idx = 0
        self._proxy_lock = asyncio.Lock()

    async def _next_proxy(self) -> str | None:
        """Return the next proxy in round-robin order (thread-safe)."""
        if not self.proxy_urls:
            return None
        async with self._proxy_lock:
            proxy = self.proxy_urls[self._proxy_idx % len(self.proxy_urls)]
            self._proxy_idx += 1
        return proxy

    async def run(self, segments: list[Segment]) -> tuple[int, int]:
        """
        Download all segments concurrently.
        Returns (done_count, failed_count).
        """
        tasks = [
            asyncio.create_task(
                self._bounded_download(
                    seg,
                    self.output_dir / str(self.job_id) / "segs"
                    / f"{seg.index:06d}.{_seg_ext(seg.url)}",
                )
            )
            for seg in segments
        ]
        results = await asyncio.gather(*tasks, return_exceptions=True)
        done = sum(1 for r in results if r is True)
        failed = len(results) - done
        return done, failed

    async def _bounded_download(self, seg: Segment, dest: Path) -> bool:
        """
        Download one segment, retrying up to max_retries times.
        Each retry rotates to the next proxy in the pool.
        The ProgressTracker is only notified on the final outcome.
        """
        async with self._semaphore:
            last_error = ""
            for attempt in range(self.max_retries + 1):
                proxy = await self._next_proxy()
                is_final = attempt == self.max_retries

                ok = await download_segment(
                    segment_id=seg.id,
                    segment_index=seg.index,
                    url=seg.url,
                    dest_path=dest,
                    headers=self.headers,
                    proxy_url=proxy,
                    timeout=self.timeout,
                    max_retries=0,           # one HTTP attempt per call; pool handles rotation
                    segment_repo=self.segment_repo,
                    tracker=self.tracker,
                    notify_tracker=is_final, # only count in tracker on last attempt
                    verify_ssl=self.verify_ssl,
                )

                if ok:
                    # Succeeded on a non-final attempt — tracker was skipped, notify now
                    if not is_final:
                        nbytes = dest.stat().st_size if dest.exists() else 0
                        await self.tracker.record_done(seg.index, nbytes)
                    return True

                if not is_final:
                    logger.debug(
                        "Segment %d attempt %d/%d failed (proxy=%s), rotating",
                        seg.index, attempt + 1, self.max_retries + 1,
                        proxy or "direct",
                    )
                    # Brief backoff before trying next proxy
                    await asyncio.sleep(min(2 ** attempt, 8))

            return False
