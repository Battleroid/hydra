"""Typed event builders for WebSocket broadcast."""
from __future__ import annotations
import uuid
from datetime import datetime, timezone


def job_status_event(job_id: uuid.UUID | str, status: str, **extra) -> dict:
    return {"type": "job_status", "job_id": str(job_id), "status": status, "ts": _now(), **extra}


def segment_done_event(job_id: uuid.UUID | str, index: int, total: int, pct: float, nbytes: int) -> dict:
    return {
        "type": "segment_done", "job_id": str(job_id),
        "data": {"index": index, "total": total, "pct": round(pct, 1), "bytes": nbytes},
        "ts": _now(),
    }


def segment_failed_event(job_id: uuid.UUID | str, index: int, error: str) -> dict:
    return {
        "type": "segment_failed", "job_id": str(job_id),
        "data": {"index": index, "error": error},
        "ts": _now(),
    }


def proxy_health_event(proxy_id: str, health: float, active: bool) -> dict:
    return {
        "type": "proxy_health", "proxy_id": proxy_id,
        "data": {"health": health, "active": active},
        "ts": _now(),
    }


def _now() -> str:
    return datetime.now(timezone.utc).isoformat()
