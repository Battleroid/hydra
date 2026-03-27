"""Async segment download worker."""
from __future__ import annotations
import asyncio
import logging
from pathlib import Path

import httpx

from hls_hydra.db.models import SegmentState
from hls_hydra.db.repositories.segment_repo import SegmentRepo
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.downloader.retry import make_download_retry

logger = logging.getLogger(__name__)


async def download_segment(
    *,
    segment_id: int,
    segment_index: int,
    url: str,
    dest_path: Path,
    headers: dict[str, str],
    proxy_url: str | None,
    timeout: int,
    max_retries: int,
    segment_repo: SegmentRepo,
    tracker: ProgressTracker,
    notify_tracker: bool = True,
    verify_ssl: bool = True,
) -> bool:
    """
    Download a single segment to dest_path.
    Updates segment state in DB.

    notify_tracker: if False, skip ProgressTracker callbacks (used for
    intermediate retry attempts in DownloadPool so counts stay accurate).

    Returns True on success, False on failure.
    """
    dest_path.parent.mkdir(parents=True, exist_ok=True)

    # If file already exists and is non-empty, count as done
    if dest_path.exists() and dest_path.stat().st_size > 0:
        await segment_repo.update_state(
            segment_id, SegmentState.DONE.value,
            file_path=str(dest_path),
            bytes_downloaded=dest_path.stat().st_size,
        )
        await tracker.record_done(segment_index, dest_path.stat().st_size)
        return True

    await segment_repo.update_state(segment_id, SegmentState.DOWNLOADING.value)
    tracker.record_downloading(segment_index)

    proxy_config = {"http://": proxy_url, "https://": proxy_url} if proxy_url else None

    retry_decorator = make_download_retry(max_retries)

    @retry_decorator
    async def _do_download():
        async with httpx.AsyncClient(
            follow_redirects=True,
            timeout=timeout,
            proxies=proxy_config,
            verify=verify_ssl,
        ) as client:
            async with client.stream("GET", url, headers=headers) as resp:
                resp.raise_for_status()
                with open(dest_path, "wb") as f:
                    async for chunk in resp.aiter_bytes(chunk_size=65536):
                        f.write(chunk)
        return dest_path.stat().st_size

    try:
        nbytes = await _do_download()
        await segment_repo.update_state(
            segment_id, SegmentState.DONE.value,
            file_path=str(dest_path),
            bytes_downloaded=nbytes,
            proxy_used=proxy_url,
        )
        if notify_tracker:
            await tracker.record_done(segment_index, nbytes)
        logger.debug("Segment %d done (%d bytes)", segment_index, nbytes)
        return True
    except Exception as exc:
        logger.warning("Segment %d failed: %s", segment_index, exc)
        await segment_repo.update_state(
            segment_id, SegmentState.FAILED.value,
            proxy_used=proxy_url,
        )
        if notify_tracker:
            await tracker.record_failed(segment_index, str(exc))
        # Clean up partial file
        if dest_path.exists():
            dest_path.unlink(missing_ok=True)
        return False
