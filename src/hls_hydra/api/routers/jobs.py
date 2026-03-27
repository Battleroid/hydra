"""Job CRUD and lifecycle endpoints."""
from __future__ import annotations
import asyncio
import json
import logging
import uuid
from datetime import datetime
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, status
from fastapi.responses import FileResponse
from pydantic import BaseModel
from sqlalchemy.ext.asyncio import AsyncSession

from hls_hydra.api.deps import get_db, get_job_manager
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
        )


@router.post("", status_code=status.HTTP_201_CREATED, response_model=JobResponse)
async def create_job(
    body: CreateJobRequest,
    mgr: JobManager = Depends(get_job_manager),
):
    job = await mgr.create_job(url=body.url, config=body.config)
    return JobResponse.from_orm(job)


@router.get("", response_model=list[JobResponse])
async def list_jobs(
    limit: int = 100,
    offset: int = 0,
    status_filter: str | None = None,
    mgr: JobManager = Depends(get_job_manager),
):
    jobs = await mgr.list_jobs(limit=limit, offset=offset)
    if status_filter:
        jobs = [j for j in jobs if j.status == status_filter]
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


@router.delete("/{job_id}", status_code=status.HTTP_204_NO_CONTENT)
async def cancel_job(job_id: uuid.UUID, mgr: JobManager = Depends(get_job_manager)):
    job = await mgr.get_job(job_id)
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found")
    await mgr.cancel_job(job_id)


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


async def _generate_gif_preview(video_path: Path, gif_path: Path) -> None:
    """Generate a 4-second animated GIF preview using ffmpeg palette method."""
    # Probe for duration
    probe = await asyncio.create_subprocess_exec(
        "ffprobe", "-v", "quiet", "-print_format", "json",
        "-show_format", str(video_path),
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
    )
    stdout, _ = await probe.communicate()
    try:
        duration = float(json.loads(stdout)["format"]["duration"])
    except Exception:
        duration = 30.0

    # Start 15% into the video (skips intros), max 30 s in
    start = min(max(duration * 0.15, 1.0), 30.0)

    cmd = [
        "ffmpeg", "-y",
        "-ss", f"{start:.2f}",
        "-i", str(video_path),
        "-t", "4",
        "-vf", (
            "fps=10,scale=320:-1:flags=lanczos,"
            "split[s0][s1];[s0]palettegen=max_colors=64[p];[s1][p]paletteuse"
        ),
        "-loop", "0",
        str(gif_path),
    ]
    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    _, stderr = await proc.communicate()
    if proc.returncode != 0:
        raise RuntimeError(f"ffmpeg GIF failed: {stderr.decode()[-300:]}")


@router.get("/{job_id}/preview")
async def get_job_preview(
    job_id: uuid.UUID,
    mgr: JobManager = Depends(get_job_manager),
):
    """Return a cached animated GIF preview of the job's output video."""
    job = await mgr.get_job(job_id)
    if job is None or job.status != "done" or not job.output_path:
        raise HTTPException(status_code=404, detail="No completed output for this job")
    output_path = Path(job.output_path)
    if not output_path.exists():
        raise HTTPException(status_code=404, detail="Output file not found on disk")

    preview_path = output_path.parent / "preview.gif"
    if not preview_path.exists():
        try:
            await _generate_gif_preview(output_path, preview_path)
        except Exception as exc:
            logger.warning("Preview generation failed for %s: %s", job_id, exc)
            raise HTTPException(status_code=500, detail=f"Preview generation failed: {exc}")

    return FileResponse(str(preview_path), media_type="image/gif")
