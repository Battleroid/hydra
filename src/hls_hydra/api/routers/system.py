"""System health and events endpoints."""
from __future__ import annotations
from datetime import datetime, timezone

from fastapi import APIRouter, Depends

from hls_hydra.api.deps import get_db
from hls_hydra.api.ws.manager import ws_manager

router = APIRouter(prefix="/system", tags=["system"])


@router.get("/health")
async def health():
    return {
        "status": "ok",
        "ts": datetime.now(timezone.utc).isoformat(),
        "ws_connections": ws_manager.connection_count,
    }
