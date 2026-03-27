"""Per-job orchestration coroutine."""
from __future__ import annotations
import asyncio
import logging
import uuid
from datetime import datetime
from pathlib import Path

from hls_hydra.config import get_settings
from hls_hydra.db.models import JobStatus, SegmentState
from hls_hydra.db.repositories.job_repo import JobRepo
from hls_hydra.db.repositories.log_repo import LogRepo
from hls_hydra.db.repositories.proxy_repo import ProxyRepo
from hls_hydra.db.repositories.segment_repo import SegmentRepo
from hls_hydra.downloader.assembler import assemble, AssemblyError
from hls_hydra.downloader.pool import DownloadPool
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.extractor.base import DRMDetectedError, ExtractionFailedError
from hls_hydra.extractor.models import StreamFormat
from hls_hydra.extractor.parsers import m3u8_parser, mpd_parser
from hls_hydra.extractor.pipeline import ExtractionPipeline

logger = logging.getLogger(__name__)


class JobRunner:
    """
    Orchestrates the full lifecycle of a single job:
    extract → parse → download → assemble
    """

    def __init__(self, job_id: uuid.UUID, session_factory, ws_broadcast=None):
        self.job_id = job_id
        self._session_factory = session_factory
        self._ws_broadcast = ws_broadcast
        self._settings = get_settings()

    async def run(self) -> None:
        async with self._session_factory() as session:
            job_repo = JobRepo(session)
            seg_repo = SegmentRepo(session)
            log_repo = LogRepo(session)
            proxy_repo = ProxyRepo(session)

            job = await job_repo.get(self.job_id)
            if job is None:
                logger.error("Job %s not found", self.job_id)
                return

            await job_repo.update_status(self.job_id, JobStatus.RUNNING.value)
            await session.commit()
            await self._broadcast({"type": "job_status", "job_id": str(self.job_id), "status": "running"})

            try:
                # Step 1: Extract stream
                await log_repo.add_job_log(self.job_id, "INFO", f"Starting extraction for {job.url}")
                await session.commit()

                pipeline = ExtractionPipeline(
                    plugins_dir=self._settings.hydra_plugins_dir
                )
                result = await pipeline.extract(job.url)

                await job_repo.set_stream_info(
                    self.job_id,
                    stream_url=result.stream_url,
                    stream_format=result.stream_format.value,
                )
                await session.commit()
                await log_repo.add_job_log(
                    self.job_id, "INFO",
                    f"Stream found via layer {result.layer_used} ({result.extractor_name}): {result.stream_url}"
                )
                await session.commit()

                # Step 2: Parse segments
                segments_info = await self._parse_segments(result)
                await log_repo.add_job_log(
                    self.job_id, "INFO", f"Parsed {len(segments_info)} segments"
                )
                await session.commit()

                # Step 3: Bulk-insert segments (idempotent)
                await seg_repo.bulk_create(self.job_id, segments_info)
                await session.commit()

                # Check for already-done segments (resume)
                output_dir = self._settings.output_dir
                already_done = await seg_repo.mark_done_if_file_exists(
                    self.job_id, output_dir
                )
                if already_done:
                    await log_repo.add_job_log(
                        self.job_id, "INFO", f"Resuming: {already_done} segments already downloaded"
                    )
                await session.commit()

                # Step 4: Get pending segments
                pending = await seg_repo.get_pending(self.job_id)
                total = len(await seg_repo.get_all(self.job_id))

            except DRMDetectedError as exc:
                await job_repo.set_drm_protected(self.job_id)
                await job_repo.set_error(self.job_id, str(exc))
                await job_repo.update_status(self.job_id, JobStatus.FAILED.value)
                await session.commit()
                await self._broadcast({
                    "type": "job_status", "job_id": str(self.job_id),
                    "status": "failed", "error": str(exc)
                })
                return

            except (ExtractionFailedError, Exception) as exc:
                logger.exception("Job %s failed during extraction: %s", self.job_id, exc)
                await job_repo.set_error(self.job_id, str(exc))
                await job_repo.update_status(self.job_id, JobStatus.FAILED.value)
                await session.commit()
                await self._broadcast({
                    "type": "job_status", "job_id": str(self.job_id),
                    "status": "failed", "error": str(exc)
                })
                return

        # Step 5: Download (outside the session context to avoid long-held connections)
        try:
            await self._download(pending, total, result.headers)
        except asyncio.CancelledError:
            logger.info("Job %s cancelled", self.job_id)
            return
        except Exception as exc:
            logger.exception("Job %s download failed: %s", self.job_id, exc)
            async with self._session_factory() as session:
                await JobRepo(session).set_error(self.job_id, str(exc))
                await JobRepo(session).update_status(self.job_id, JobStatus.FAILED.value)
                await session.commit()
            return

        # Step 6: Assemble
        try:
            output_path = await assemble(
                str(self.job_id),
                self._settings.output_dir,
            )
            async with self._session_factory() as session:
                await JobRepo(session).set_output(self.job_id, str(output_path))
                await JobRepo(session).update_status(self.job_id, JobStatus.DONE.value)
                await session.commit()
            await self._broadcast({
                "type": "job_status", "job_id": str(self.job_id),
                "status": "done", "output": str(output_path)
            })
            logger.info("Job %s complete: %s", self.job_id, output_path)

        except AssemblyError as exc:
            logger.error("Job %s assembly failed: %s", self.job_id, exc)
            async with self._session_factory() as session:
                await JobRepo(session).set_error(self.job_id, str(exc))
                await JobRepo(session).update_status(self.job_id, JobStatus.FAILED.value)
                await session.commit()
            await self._broadcast({
                "type": "job_status", "job_id": str(self.job_id),
                "status": "failed", "error": str(exc)
            })

    async def _parse_segments(self, result) -> list:
        if result.stream_format == StreamFormat.HLS or result.stream_url.endswith(".m3u8"):
            return await m3u8_parser.fetch_and_parse(
                result.stream_url,
                headers=result.headers,
                cookies=result.cookies,
            )
        elif result.stream_format == StreamFormat.DASH or result.stream_url.endswith(".mpd"):
            return await mpd_parser.fetch_and_parse(result.stream_url, headers=result.headers)
        else:
            # Single direct URL (e.g. MP4)
            from hls_hydra.extractor.models import SegmentInfo
            return [SegmentInfo(index=0, url=result.stream_url, duration=0.0)]

    async def _download(self, pending_segments, total_segments: int, headers: dict) -> None:
        settings = self._settings

        async with self._session_factory() as session:
            proxy_repo = ProxyRepo(session)
            seg_repo = SegmentRepo(session)
            proxies = await proxy_repo.get_all_active()
            proxy_urls = [
                f"http://{p.ip}:{p.port}" for p in proxies if p.health > 0.3
            ]

        tracker = ProgressTracker(str(self.job_id), total_segments)

        async def on_progress(prog):
            await self._broadcast({
                "type": "segment_done" if prog.state == "done" else "segment_failed",
                "job_id": str(self.job_id),
                "data": {
                    "index": prog.segment_index,
                    "total": prog.total_segments,
                    "pct": tracker.pct,
                    "bytes": prog.bytes_downloaded,
                    "error": prog.error,
                }
            })

        tracker.on_update(on_progress)

        async with self._session_factory() as session:
            seg_repo = SegmentRepo(session)
            pool = DownloadPool(
                job_id=self.job_id,
                concurrency=settings.max_concurrent_segments,
                headers=headers,
                proxy_urls=proxy_urls,
                timeout=settings.segment_timeout_seconds,
                max_retries=settings.max_retries_per_segment,
                output_dir=settings.output_dir,
                segment_repo=seg_repo,
                tracker=tracker,
            )
            done, failed = await pool.run(pending_segments)
            await session.commit()

        logger.info("Job %s download: %d done, %d failed", self.job_id, done, failed)

    async def _broadcast(self, event: dict) -> None:
        if self._ws_broadcast:
            try:
                await self._ws_broadcast(event)
            except Exception:
                pass

    def _now(self):
        return datetime.utcnow()
