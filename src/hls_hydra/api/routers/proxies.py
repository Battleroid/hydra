"""Proxy pool endpoints."""
from __future__ import annotations
import uuid
from datetime import datetime

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel

from hls_hydra.api.deps import get_proxy_manager

router = APIRouter(prefix="/proxies", tags=["proxies"])


class AddProxyRequest(BaseModel):
    ip: str
    port: int
    proxy_type: str = "http"


class SpawnProxiesRequest(BaseModel):
    provider: str  # digitalocean, aws, gcp, flyio
    count: int = 1
    region: str = "us-east-1"


class ProxyResponse(BaseModel):
    id: str
    ip: str
    port: int
    proxy_type: str
    health: float
    cloud_provider: str | None
    region: str | None
    is_active: bool
    successes: int
    failures: int

    @classmethod
    def from_orm(cls, p) -> "ProxyResponse":
        return cls(
            id=str(p.id), ip=p.ip, port=p.port, proxy_type=p.proxy_type,
            health=p.health, cloud_provider=p.cloud_provider,
            region=p.region, is_active=p.is_active,
            successes=p.successes, failures=p.failures,
        )


@router.get("", response_model=list[ProxyResponse])
async def list_proxies(mgr=Depends(get_proxy_manager)):
    from hls_hydra.api.deps import _session_factory
    async with _session_factory() as session:
        from hls_hydra.db.repositories.proxy_repo import ProxyRepo
        repo = ProxyRepo(session)
        proxies = await repo.get_all_active()
    return [ProxyResponse.from_orm(p) for p in proxies]


@router.post("", response_model=ProxyResponse, status_code=201)
async def add_proxy(body: AddProxyRequest, mgr=Depends(get_proxy_manager)):
    proxy = await mgr.add_proxy(ip=body.ip, port=body.port, proxy_type=body.proxy_type)
    return ProxyResponse.from_orm(proxy)


@router.post("/spawn", response_model=list[ProxyResponse], status_code=201)
async def spawn_proxies(body: SpawnProxiesRequest, mgr=Depends(get_proxy_manager)):
    try:
        proxies = await mgr.spawn_proxies(
            provider=body.provider, count=body.count, region=body.region
        )
        return [ProxyResponse.from_orm(p) for p in proxies]
    except (ValueError, RuntimeError) as e:
        raise HTTPException(status_code=400, detail=str(e))
