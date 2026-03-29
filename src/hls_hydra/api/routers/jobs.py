"""Job CRUD and lifecycle endpoints."""
from __future__ import annotations
import asyncio
import json
import logging
import mimetypes
import shutil
import uuid
from datetime import datetime
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Depends, File, Form, HTTPException, UploadFile, status
from fastapi.responses import FileResponse
from pydantic import BaseModel
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.api.deps import get_db, get_job_manager
from hls_hydra.config import get_settings
from hls_hydra.downloader import gif as gif_gen
from hls_hydra.db.models import JobStatus
from hls_hydra.db.repositories.log_repo import LogRepo
from hls_hydra.db.repositories.segment_repo import SegmentRepo
from hls_hydra.job.manager import JobManager
from hls_hydra.job.state import InvalidStateTransitionError

logger = logging.getLogger(__name__)

router = APIRouter(prefix="/jobs", tags=["jobs"])


class CreateJobRequest(BaseModel):
    url: str  # page URL to rip (not a stream URL)
    config: dict[str, Any] = {}

class BatchJobRequest(BaseModel):
    urls: list[str]
    config: dict[str, Any] = {}

class BatchJobResult(BaseModel):
    url: str
    job_id: str | None = None
    error: str | None = None
    config: dict[str, Any] = {}


class SegmentResponse(BaseModel):
    id: int
    index: int
    state: str
    proxy_used: str | None
    bytes_downloaded: int
    file_path: str | None


class LogEntryResponse(BaseModel):
    ts: datetime
    level: str
    msg: str


class JobResponse(BaseModel):
    id: str
    url: str
    status: str
    stream_url: str | None
    stream_format: str | None
    output_path: str | None
    drm_protected: bool
    config: dict[str, Any]
    created_at: datetime
    started_at: datetime | None
    ended_at: datetime | None
    error_msg: str | None
    total_segments: int
    segments_done: int
    total_bytes: int
    avg_speed_bps: int
    peak_speed_bps: int
    hidden: bool

    @classmethod
    def from_orm(cls, job) -> "JobResponse":
        return cls(
            id=str(job.id),
            url=job.url,
            status=job.status,
            stream_url=job.stream_url,
            stream_format=job.stream_format,
            output_path=job.output_path,
            drm_protected=job.drm_protected,
            config=job.config or {},
            created_at=job.created_at,
            started_at=job.started_at,
            ended_at=job.ended_at,
            error_msg=job.error_msg,
            total_segments=getattr(job, "total_segments", 0) or 0,
            segments_done=getattr(job, "segments_done", 0) or 0,
            total_bytes=getattr(job, "total_bytes", 0) or 0,
            avg_speed_bps=getattr(job, "avg_speed_bps", 0) or 0,
            peak_speed_bps=getattr(job, "peak_speed_bps", 0) or 0,
            hidden=getattr(job, "hidden", False) or False,
        )


@router.post("", status_code=status.HTTP_201_CREATED, response_model=JobResponse)
async def create_job(
    body: CreateJobRequest,
    mgr: JobManager = Depends(get_job_manager),
):
    job = await mgr.create_job(url=body.url, config=body.config)
    return JobResponse.from_orm(job)


def _parse_url_lines(text: str) -> list[str]:
    """Extract non-empty, non-comment lines from a block of text."""
    return [
        line.strip()
        for line in text.splitlines()
        if line.strip() and not line.strip().startswith("#")
    ]


async def _create_and_start_batch(
    urls: list[str], config: dict, mgr: JobManager
) -> list[BatchJobResult]:
    results: list[BatchJobResult] = []
    for url in urls:
        try:
            job = await mgr.create_job(url=url, config=config)
            await mgr.start_job(job.id)
            results.append(BatchJobResult(url=url, job_id=str(job.id)))
        except Exception as exc:
            results.append(BatchJobResult(url=url, error=str(exc)))
    return results


@router.post("/batch", response_model=list[BatchJobResult], status_code=status.HTTP_201_CREATED)
async def batch_create_jobs(
    body: BatchJobRequest,
    mgr: JobManager = Depends(get_job_manager),
):
    """Create and start multiple jobs from a JSON list of URLs."""
    urls = [u.strip() for u in body.urls if u.strip()]
    if not urls:
        raise HTTPException(status_code=400, detail="No URLs provided")
    return await _create_and_start_batch(urls, body.config, mgr)


@router.post("/import", response_model=list[BatchJobResult], status_code=status.HTTP_201_CREATED)
async def import_jobs_from_file(
    file: UploadFile = File(...),
    config: str = Form("{}"),
    mgr: JobManager = Depends(get_job_manager),
):
    """Create and start jobs from an uploaded text file (one URL per line, # for comments)."""
    import json as _json
    content = await file.read()
    try:
        parsed_config = _json.loads(config)
    except Exception:
        parsed_config = {}
    urls = _parse_url_lines(content.decode("utf-8", errors="ignore"))
    if not urls:
        raise HTTPException(status_code=400, detail="No URLs found in file")
    return await _create_and_start_batch(urls, parsed_config, mgr)


@router.get("", response_model=list[JobResponse])
async def list_jobs(
    limit: int = 100,
    offset: int = 0,
    status_filter: str | None = None,
    exclude_hidden: bool = False,
    mgr: JobManager = Depends(get_job_manager),
):
    jobs = await mgr.list_jobs(limit=limit, offset=offset, status=status_filter)
    if exclude_hidden:
        jobs = [j for j in jobs if not getattr(j, "hidden", False)]
    return [JobResponse.from_orm(j) for j in jobs]


@router.get("/{job_id}", response_model=JobResponse)
async def get_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    return JobResponse.from_orm(job)


@router.post("/{job_id}/start", response_model=JobResponse)
async def start_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    try:
        job = await mgr.start_job(job_id)
    except ValueError as e:
        raise HTTPException(status_code=404, detail=str(e))
    except InvalidStateTransitionError as e:
        raise HTTPException(status_code=409, detail=str(e))
    return JobResponse.from_orm(job)


@router.post("/{job_id}/pause", status_code=status.HTTP_204_NO_CONTENT)
async def pause_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    await mgr.pause_job(job_id)


@router.post("/{job_id}/cancel", status_code=status.HTTP_204_NO_CONTENT)
async def cancel_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Cancel a running job (marks it failed, keeps the record)."""
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    await mgr.cancel_job(job_id)


@router.delete("/{job_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Cancel if running, delete the DB record, and remove all associated files."""
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")

    output_path = job.output_path
    await mgr.delete_job(job_id)

    cfg = get_settings()

    # Remove output file (may sit outside the job dir when using custom templates)
    if output_path:
        try:
            Path(output_path).unlink(missing_ok=True)
        except Exception:
            pass

    # Remove job working directory (output files under the template path)
    job_dir = cfg.output_dir / str(job_id)
    if job_dir.exists():
        shutil.rmtree(job_dir, ignore_errors=True)

    # Remove temp directory (segments, concat.txt from in-progress or stale jobs)
    temp_dir = cfg.temp_dir / str(job_id)
    if temp_dir.exists():
        shutil.rmtree(temp_dir, ignore_errors=True)

    # Remove preview GIF
    (cfg.previews_dir / f"{job_id}.gif").unlink(missing_ok=True)


@router.post("/{job_id}/retry", response_model=JobResponse)
async def retry_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Reset a failed or completed job and restart it."""
    try:
        job = await mgr.retry_job(job_id)
    except ValueError as e:
        raise HTTPException(status_code=404, detail=str(e))
    except Exception as e:
        raise HTTPException(status_code=409, detail=str(e))
    return JobResponse.from_orm(job)


@router.post("/{job_id}/hide", status_code=status.HTTP_204_NO_CONTENT)
async def hide_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Clear a job from the downloads view without deleting its file on disk."""
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    await mgr.set_hidden(job_id, True)


@router.post("/{job_id}/unhide", status_code=status.HTTP_204_NO_CONTENT)
async def unhide_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Restore a hidden job to the downloads view."""
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    await mgr.set_hidden(job_id, False)


def _parse_fps(fps_str: str) -> float | None:
    try:
        if "/" in fps_str:
            num, den = fps_str.split("/", 1)
            return round(int(num) / int(den), 2) if int(den) else None
        return round(float(fps_str), 2)
    except Exception:
        return None


@router.get("/{job_id}/media-info")
async def get_job_media_info(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Return ffprobe metadata for the job's output file."""
    job = await mgr.get_job(job_id)
    if job is None or not job.output_path:
        raise HTTPException(status_code=404, detail="No output file for this job")
    path = Path(job.output_path)
    if not path.exists():
        raise HTTPException(status_code=404, detail="Output file not found on disk")

    info: dict[str, Any] = {"file_size": path.stat().st_size}

    try:
        proc = await asyncio.create_subprocess_exec(
            "ffprobe", "-v", "quiet", "-print_format", "json",
            "-show_streams", "-show_format", str(path),
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )
        stdout, _ = await asyncio.wait_for(proc.communicate(), timeout=15)
        if proc.returncode == 0:
            data = json.loads(stdout)
            fmt = data.get("format", {})
            if fmt.get("duration"):
                info["duration"] = float(fmt["duration"])
            if fmt.get("bit_rate"):
                info["bitrate"] = int(fmt["bit_rate"])
            for stream in data.get("streams", []):
                if stream.get("codec_type") == "video" and "video_codec" not in info:
                    info["video_codec"] = stream.get("codec_name")
                    info["width"] = stream.get("width")
                    info["height"] = stream.get("height")
                    fps = _parse_fps(stream.get("r_frame_rate", ""))
                    if fps:
                        info["fps"] = fps
                elif stream.get("codec_type") == "audio" and "audio_codec" not in info:
                    info["audio_codec"] = stream.get("codec_name")
    except Exception as exc:
        logger.warning("media-info ffprobe failed for %s: %s", job_id, exc)

    return info


@router.get("/{job_id}/segments", response_model=list[SegmentResponse])
async def get_job_segments(
    job_id: uuid.UUID,
    db: AsyncSession = Depends(get_db),
):
    repo = SegmentRepo(db)
    segments = await repo.get_all(job_id)
    return [
        SegmentResponse(
            id=s.id,
            index=s.index,
            state=s.state,
            proxy_used=s.proxy_used,
            bytes_downloaded=s.bytes_downloaded or 0,
            file_path=s.file_path,
        )
        for s in segments
    ]


@router.get("/{job_id}/logs", response_model=list[LogEntryResponse])
async def get_job_logs(
    job_id: uuid.UUID,
    limit: int = 100,
    db: AsyncSession = Depends(get_db),
):
    repo = LogRepo(db)
    logs = await repo.get_job_logs(job_id, limit=limit)
    return [
        LogEntryResponse(ts=log.ts, level=log.level, msg=log.msg)
        for log in logs
    ]


@router.get("/{job_id}/stream")
async def stream_job_file(
    job_id: uuid.UUID,
    mgr: JobManager = Depends(get_job_manager),
):
    """Serve the output file inline for in-browser playback (supports range requests)."""
    job = await mgr.get_job(job_id)
    if job is None or not job.output_path:
        raise HTTPException(status_code=404, detail="No output file for this job")
    path = Path(job.output_path)
    if not path.exists():
        raise HTTPException(status_code=404, detail="Output file not found on disk")
    mime = mimetypes.guess_type(path.name)[0] or "video/mp4"
    return FileResponse(
        str(path),
        media_type=mime,
        headers={
            "Content-Disposition": f'inline; filename="{path.name}"',
            "Accept-Ranges": "bytes",
        },
    )


@router.get("/{job_id}/download")
async def download_job_file(
    job_id: uuid.UUID,
    mgr: JobManager = Depends(get_job_manager),
):
    """Serve the assembled output file as an attachment download."""
    job = await mgr.get_job(job_id)
    if job is None or not job.output_path:
        raise HTTPException(status_code=404, detail="No output file for this job")
    path = Path(job.output_path)
    if not path.exists():
        raise HTTPException(status_code=404, detail="Output file not found on disk")
    return FileResponse(
        str(path),
        media_type="application/octet-stream",
        filename=path.name,
        headers={"Content-Disposition": f'attachment; filename="{path.name}"'},
    )


@router.get("/{job_id}/preview")
async def get_job_preview(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    """Return the GIF preview, generating it on-demand if not already cached."""
    job = await mgr.get_job(job_id)
    if job is None or job.status != "done" or not job.output_path:
        raise HTTPException(status_code=404, detail="No completed output for this job")
    output_path = Path(job.output_path)
    if not output_path.exists():
        raise HTTPException(status_code=404, detail="Output file not found on disk")
    cfg = get_settings()
    preview_path = cfg.previews_dir / f"{job_id}.gif"
    if not preview_path.exists():
        try:
            await gif_gen.generate(output_path, preview_path)
        except Exception as exc:
            logger.warning("On-demand preview failed for %s: %s", job_id, exc)
            raise HTTPException(status_code=500, detail=f"Preview generation failed: {exc}")
    return FileResponse(str(preview_path), media_type="image/gif")
