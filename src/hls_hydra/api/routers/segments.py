"""Segment status endpoints."""
from __future__ import annotations
import uuid
from datetime import datetime

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel

from hls_hydra.api.deps import get_db
from hls_hydra.db.repositories.segment_repo import SegmentRepo

router = APIRouter(prefix="/jobs/{job_id}/segments", tags=["segments"])


class SegmentResponse(BaseModel):
    id: int
    index: int
    url: str
    state: str
    retries: int
    bytes_downloaded: int
    proxy_used: str | None
    file_path: str | None
    duration: float | None

    @classmethod
    def from_orm(cls, seg) -> "SegmentResponse":
        return cls(
            id=seg.id, index=seg.index, url=seg.url, state=seg.state,
            retries=seg.retries, bytes_downloaded=seg.bytes_downloaded,
            proxy_used=seg.proxy_used, file_path=seg.file_path,
            duration=seg.duration,
        )


@router.get("", response_model=list[SegmentResponse])
async def list_segments(job_id: uuid.UUID, db=Depends(get_db)):
    repo = SegmentRepo(db)
    segments = await repo.get_all(job_id)
    return [SegmentResponse.from_orm(s) for s in segments]
