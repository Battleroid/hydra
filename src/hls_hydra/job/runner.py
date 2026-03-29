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
import shutil

from hls_hydra.downloader import aria2 as aria2_dl
from hls_hydra.downloader import gif as gif_gen
from hls_hydra.downloader.assembler import assemble, AssemblyError
from hls_hydra.downloader.output_template import resolve as resolve_output_template
from hls_hydra.downloader.pool import DownloadPool
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.downloader.utils import seg_ext
from hls_hydra.extractor.base import DRMDetectedError, ExtractionFailedError
from hls_hydra.extractor.models import StreamFormat
from hls_hydra.extractor.parsers import m3u8_parser, mpd_parser
from hls_hydra.extractor.pipeline import ExtractionPipeline

logger = logging.getLogger(__name__)


async def _generate_gif_preview(video_path: Path, gif_path: Path, job_id) -> None:
    try:
        await gif_gen.generate(video_path, gif_path)
    except Exception as exc:
        logger.warning("GIF preview error for %s: %s", job_id, exc)


class JobRunner:
    """
    Orchestrates the full lifecycle of a single job:
    extract → parse → download (with auto-proxy) → assemble
    """

    def __init__(self, job_id: uuid.UUID, session_factory,
                 ws_broadcast=None, proxy_manager=None):
        self.job_id = job_id
        self._session_factory = session_factory
        self._ws_broadcast = ws_broadcast
        self._proxy_manager = proxy_manager  # optional; enables auto-spawn
        self._settings = get_settings()

    async def run(self) -> None:
        async with self._session_factory() as session:
            job_repo = JobRepo(session)
            seg_repo = SegmentRepo(session)
            log_repo = LogRepo(session)

            job = await job_repo.get(self.job_id)
            if job is None:
                logger.error("Job %s not found", self.job_id)
                return

            await job_repo.update_status(self.job_id, JobStatus.RUNNING.value)
            await session.commit()
            await self._broadcast({
                "type": "job_status", "job_id": str(self.job_id), "status": "running"
            })

            try:
                # Step 1: Extract stream
                await log_repo.add_job_log(
                    self.job_id, "INFO", f"Starting extraction for {job.url}"
                )
                await session.commit()

                pipeline = ExtractionPipeline(
                    plugins_dir=self._settings.hydra_plugins_dir
                )
                await self._broadcast({
                    "type": "job_progress",
                    "job_id": str(self.job_id),
                    "phase": "extracting",
                })
                try:
                    result = await asyncio.wait_for(
                        pipeline.extract(job.url, config=job.config or {}),
                        timeout=self._settings.extraction_timeout_seconds,
                    )
                except asyncio.TimeoutError:
                    raise RuntimeError(
                        f"Extraction timed out after {self._settings.extraction_timeout_seconds}s"
                    )

                await job_repo.set_stream_info(
                    self.job_id,
                    stream_url=result.stream_url,
                    stream_format=result.stream_format.value,
                )
                await session.commit()
                await log_repo.add_job_log(
                    self.job_id, "INFO",
                    f"Stream found via layer {result.layer_used} "
                    f"({result.extractor_name}): {result.stream_url}"
                )
                await session.commit()

                await self._broadcast({
                    "type": "job_progress",
                    "job_id": str(self.job_id),
                    "phase": "parsing",
                })

                # Step 2: Parse segments
                segments_info = await self._parse_segments(result)
                await log_repo.add_job_log(
                    self.job_id, "INFO", f"Parsed {len(segments_info)} segments"
                )
                await session.commit()

                # Step 3: Bulk-insert segments (idempotent)
                await seg_repo.bulk_create(self.job_id, segments_info)
                await session.commit()

                # Check for already-done segments (resume — check temp dir)
                already_done = await seg_repo.mark_done_if_file_exists(
                    self.job_id, self._settings.temp_dir
                )
                if already_done:
                    await log_repo.add_job_log(
                        self.job_id, "INFO",
                        f"Resuming: {already_done} segments already downloaded"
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

        # Step 5: Download (outside the session context)
        await self._broadcast({
            "type": "job_progress",
            "job_id": str(self.job_id),
            "phase": "downloading",
            "total_segments": len(pending),
        })
        try:
            await self._download(
                pending, total, result.headers,
                stream_format=result.stream_format,
                config=job.config or {},
            )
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
            await self._broadcast({
                "type": "job_progress",
                "job_id": str(self.job_id),
                "phase": "assembling",
            })
            # assemble() reads segments from temp_dir and writes staged output there
            staged_path = await assemble(str(self.job_id), self._settings.temp_dir)

            # Resolve the user-configured output template to get the final path.
            tmpl = (job.config or {}).get("output_template") or self._settings.output_template
            rel = resolve_output_template(
                tmpl,
                job_id=str(self.job_id),
                source_url=job.url,
                metadata=result.metadata,
                ext=staged_path.suffix.lstrip("."),
                created_at=getattr(job, "created_at", None),
            )
            output_path = self._settings.output_dir / rel
            output_path.parent.mkdir(parents=True, exist_ok=True)
            shutil.move(str(staged_path), output_path)

            # Clean up temp directory (segments, concat.txt, etc.)
            temp_job_dir = self._settings.temp_dir / str(self.job_id)
            if temp_job_dir.exists():
                shutil.rmtree(temp_job_dir, ignore_errors=True)

            async with self._session_factory() as session:
                await JobRepo(session).set_output(self.job_id, str(output_path))
                await self._persist_job_stats(session)
                await JobRepo(session).update_status(self.job_id, JobStatus.DONE.value)
                await session.commit()
            await self._broadcast({
                "type": "job_status", "job_id": str(self.job_id),
                "status": "done", "output": str(output_path)
            })
            logger.info("Job %s complete: %s", self.job_id, output_path)

            # Step 7: Generate GIF preview in the background (non-blocking)
            previews_dir = self._settings.previews_dir
            previews_dir.mkdir(parents=True, exist_ok=True)
            gif_path = previews_dir / f"{self.job_id}.gif"
            asyncio.create_task(
                _generate_gif_preview(output_path, gif_path, self.job_id)
            )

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
                result.stream_url, headers=result.headers, cookies=result.cookies,
            )
        elif result.stream_format == StreamFormat.DASH or result.stream_url.endswith(".mpd"):
            return await mpd_parser.fetch_and_parse(
                result.stream_url, headers=result.headers
            )
        else:
            from hls_hydra.extractor.models import SegmentInfo
            return [SegmentInfo(index=0, url=result.stream_url, duration=0.0)]

    async def _download(
        self,
        pending_segments,
        total_segments: int,
        headers: dict,
        stream_format=None,
        config: dict | None = None,
    ) -> None:
        settings = self._settings
        auto_spawned_ids: list[uuid.UUID] = []
        config = config or {}
        verify_ssl = not config.get("nocheckcertificate", False)

        # --- Auto-spawn: ensure pool has proxies before starting ---
        if self._proxy_manager:
            spawned = await self._proxy_manager.auto_spawn_if_needed(
                reason="pre-download pool check"
            )
            auto_spawned_ids.extend(p.id for p in spawned)
            if spawned:
                await self._log(
                    f"Auto-spawned {len(spawned)} proxy/proxies before download"
                )

        try:
            # Direct (non-segmented) downloads: signed URLs are usually IP-bound
            # and will 403 via a proxy — unless the user explicitly forces proxy use.
            is_direct = stream_format == StreamFormat.UNKNOWN
            force_proxy = config.get("force_proxy", settings.force_proxy)

            # For direct downloads, prefer aria2c — but not when forcing proxy.
            if is_direct and not force_proxy and len(pending_segments) == 1 and aria2_dl.is_available():
                await self._download_with_aria2(
                    pending_segments[0], total_segments, headers, verify_ssl
                )
                return

            proxy_urls = [] if (is_direct and not force_proxy) else await self._get_proxy_urls()
            tracker = ProgressTracker(str(self.job_id), total_segments)
            tracker.on_update(self._make_progress_callback(tracker))

            async with self._session_factory() as session:
                seg_repo = SegmentRepo(session)
                pool = DownloadPool(
                    job_id=self.job_id,
                    concurrency=settings.max_concurrent_segments,
                    headers=headers,
                    proxy_urls=proxy_urls,
                    timeout=settings.segment_timeout_seconds,
                    max_retries=settings.max_retries_per_segment,
                    output_dir=settings.temp_dir,
                    segment_repo=seg_repo,
                    tracker=tracker,
                    verify_ssl=verify_ssl,
                )
                done, failed = await pool.run(pending_segments)
                await session.commit()

            logger.info(
                "Job %s first pass: %d done, %d failed out of %d",
                self.job_id, done, failed, len(pending_segments),
            )

            # --- Auto-spawn: scale up if failure rate is high (rate limiting) ---
            if (self._proxy_manager and failed > 0 and len(pending_segments) > 0):
                failure_rate = failed / len(pending_segments)
                if failure_rate >= settings.proxy_auto_spawn_failure_threshold:
                    logger.info(
                        "Failure rate %.0f%% exceeds threshold %.0f%% — spawning more proxies",
                        failure_rate * 100,
                        settings.proxy_auto_spawn_failure_threshold * 100,
                    )
                    await self._log(
                        f"High failure rate ({failure_rate:.0%}) detected — "
                        "auto-spawning additional proxies and retrying"
                    )
                    extra = await self._proxy_manager.auto_spawn_if_needed(
                        reason=f"failure rate {failure_rate:.0%}"
                    )
                    auto_spawned_ids.extend(p.id for p in extra)

                    # Retry the failed segments with the fresh proxy pool
                    if extra:
                        async with self._session_factory() as session:
                            seg_repo = SegmentRepo(session)
                            # reset_stale covers the ones still marked 'downloading';
                            # failed ones need explicit reset
                            failed_segs = [
                                s for s in await seg_repo.get_all(self.job_id)
                                if s.state == "failed"
                            ]
                            for seg in failed_segs:
                                await seg_repo.update_state(seg.id, "pending")
                            await session.commit()

                        retry_pending = failed_segs
                        if retry_pending:
                            retry_urls = [] if is_direct else await self._get_proxy_urls()
                            tracker2 = ProgressTracker(str(self.job_id), total_segments)
                            tracker2.on_update(self._make_progress_callback(tracker2))
                            async with self._session_factory() as session:
                                seg_repo = SegmentRepo(session)
                                pool2 = DownloadPool(
                                    job_id=self.job_id,
                                    concurrency=settings.max_concurrent_segments,
                                    headers=headers,
                                    proxy_urls=retry_urls,
                                    timeout=settings.segment_timeout_seconds,
                                    max_retries=settings.max_retries_per_segment,
                                    output_dir=settings.temp_dir,
                                    segment_repo=seg_repo,
                                    tracker=tracker2,
                                    verify_ssl=verify_ssl,
                                )
                                done2, failed2 = await pool2.run(retry_pending)
                                await session.commit()
                            logger.info(
                                "Job %s retry pass: %d done, %d still failed",
                                self.job_id, done2, failed2,
                            )

        finally:
            # --- Auto-teardown: destroy proxies spawned for this job ---
            if self._proxy_manager and auto_spawned_ids:
                await self._proxy_manager.teardown_auto_spawned(auto_spawned_ids)

    async def _download_with_aria2(
        self, segment, total_segments: int, headers: dict, verify_ssl: bool
    ) -> None:
        """Download a single direct-URL segment via aria2c."""
        settings = self._settings
        dest = (
            settings.temp_dir
            / str(self.job_id)
            / "segs"
            / f"{segment.index:06d}.{seg_ext(segment.url)}"
        )

        await self._log("Using aria2c for direct download (multi-connection)")

        async with self._session_factory() as session:
            await SegmentRepo(session).update_state(segment.id, SegmentState.DOWNLOADING.value)
            await session.commit()

        # Emit initial progress so the UI shows 0 %
        await self._broadcast({
            "type": "segment_done",
            "job_id": str(self.job_id),
            "segments_done": 0,
            "total_segments": 100,
        })

        async def on_progress(pct: int, downloaded: int, total: int) -> None:
            await self._broadcast({
                "type": "segment_done",
                "job_id": str(self.job_id),
                "segments_done": pct,
                "total_segments": 100,
            })

        try:
            await aria2_dl.download(
                segment.url,
                dest,
                headers=headers,
                verify_ssl=verify_ssl,
                connections=16,
                on_progress=on_progress,
            )
        except Exception as exc:
            async with self._session_factory() as session:
                await SegmentRepo(session).update_state(segment.id, SegmentState.FAILED.value)
                await session.commit()
            raise

        nbytes = dest.stat().st_size
        async with self._session_factory() as session:
            await SegmentRepo(session).update_state(
                segment.id, SegmentState.DONE.value,
                file_path=str(dest), bytes_downloaded=nbytes,
            )
            await session.commit()

        await self._log(f"aria2c download complete: {nbytes / 1_048_576:.1f} MB")
        await self._broadcast({
            "type": "segment_done",
            "job_id": str(self.job_id),
            "segments_done": 100,
            "total_segments": 100,
        })

    async def _get_proxy_urls(self) -> list[str]:
        async with self._session_factory() as session:
            proxies = await ProxyRepo(session).get_all_active()
        return [
            f"http://{p.ip}:{p.port}" for p in proxies if p.health > 0.3
        ]

    def _make_progress_callback(self, tracker: ProgressTracker):
        async def on_progress(prog):
            pct = round(tracker.pct, 1)
            await self._broadcast({
                "type": "segment_done" if prog.state == "done" else "segment_failed",
                "job_id": str(self.job_id),
                # Top-level for updateJobRow progress bar compatibility
                "segments_done": pct,
                "total_segments": 100,
                "data": {
                    "index": prog.segment_index,
                    "total": prog.total_segments,
                    "pct": pct,
                    "bytes": prog.bytes_downloaded,
                    "error": prog.error,
                    # Per-segment speed
                    "seg_speed_bps": int(prog.speed_bps),
                    "seg_duration": prog.duration_seconds,
                    # Overall job speed
                    "job_speed_bps": int(tracker.speed_bps),
                    "job_total_bytes": tracker.total_bytes,
                    "job_elapsed_s": round(tracker.elapsed_seconds, 1),
                }
            })
        return on_progress

    async def _persist_job_stats(self, session) -> None:
        """Compute and persist download statistics from segment data."""
        seg_repo = SegmentRepo(session)
        all_segs = await seg_repo.get_all(self.job_id)
        total = len(all_segs)
        done = sum(1 for s in all_segs if s.state == SegmentState.DONE.value)
        total_bytes = sum(s.bytes_downloaded for s in all_segs)

        # Compute speed from job timing
        job = await JobRepo(session).get(self.job_id)
        avg_bps = 0
        if job and job.started_at:
            elapsed = (datetime.utcnow() - job.started_at).total_seconds()
            if elapsed > 0:
                avg_bps = int(total_bytes / elapsed)

        await JobRepo(session).set_job_stats(
            self.job_id,
            total_segments=total,
            segments_done=done,
            total_bytes=total_bytes,
            avg_speed_bps=avg_bps,
            peak_speed_bps=0,  # TODO: track peak during download
        )

    async def _log(self, msg: str, level: str = "INFO") -> None:
        try:
            async with self._session_factory() as session:
                await LogRepo(session).add_job_log(self.job_id, level, msg)
                await session.commit()
        except Exception:
            pass

    async def _broadcast(self, event: dict) -> None:
        if self._ws_broadcast:
            try:
                await self._ws_broadcast(event)
            except Exception:
                pass

    def _now(self):
        return datetime.utcnow()
