"""Proxy pool endpoints."""
from __future__ import annotations
import uuid
from datetime import datetime

from fastapi import APIRouter, Body, Depends, HTTPException, Request, status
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
    spawned_at: datetime | None = None

    @classmethod
    def from_orm(cls, p) -> "ProxyResponse":
        return cls(
            id=str(p.id), ip=p.ip, port=p.port, proxy_type=p.proxy_type,
            health=p.health, cloud_provider=p.cloud_provider,
            region=p.region, is_active=p.is_active,
            successes=p.successes, failures=p.failures,
            spawned_at=getattr(p, "spawned_at", None),
        )


@router.get("", response_model=list[ProxyResponse])
async def list_proxies(mgr=Depends(get_proxy_manager)):
    from hls_hydra.api.deps import _session_factory
    from hls_hydra.db.repositories.proxy_repo import ProxyRepo
    async with _session_factory() as session:
        repo = ProxyRepo(session)
        proxies = await repo.get_all_active()
    return [ProxyResponse.from_orm(p) for p in proxies]


@router.get("/{proxy_id}", response_model=ProxyResponse)
async def get_proxy(proxy_id: uuid.UUID, mgr=Depends(get_proxy_manager)):
    proxy = await mgr.get(proxy_id)
    if proxy is None:
        raise HTTPException(status_code=404, detail="Proxy not found")
    return ProxyResponse.from_orm(proxy)


@router.post("", response_model=ProxyResponse, status_code=201)
async def add_proxy(body: AddProxyRequest, mgr=Depends(get_proxy_manager)):
    proxy = await mgr.add_proxy(ip=body.ip, port=body.port, proxy_type=body.proxy_type)
    return ProxyResponse.from_orm(proxy)


@router.delete("/{proxy_id}", status_code=status.HTTP_204_NO_CONTENT)
async def deactivate_proxy(proxy_id: uuid.UUID, mgr=Depends(get_proxy_manager)):
    proxy = await mgr.get(proxy_id)
    if proxy is None:
        raise HTTPException(status_code=404, detail="Proxy not found")
    from hls_hydra.api.deps import _session_factory
    from hls_hydra.db.repositories.proxy_repo import ProxyRepo
    async with _session_factory() as session:
        await ProxyRepo(session).deactivate(proxy_id)


@router.post("/bulk", status_code=200)
async def bulk_add_proxies(request: Request, mgr=Depends(get_proxy_manager)):
    """
    Add multiple proxies at once from a plain-text list (one entry per line).

    Accepted formats per line:
      ip:port
      http://ip:port
      socks5://ip:port

    Body: plain text (Content-Type: text/plain) or a JSON string.
    Returns: {"added": N, "skipped": M}
    """
    from hls_hydra.proxy.free_list import _parse_lines
    body = (await request.body()).decode()
    entries = _parse_lines(body)
    added = 0
    skipped = 0
    for ip, port, proxy_type in entries:
        try:
            await mgr.add_proxy(ip=ip, port=port, proxy_type=proxy_type)
            added += 1
        except Exception:
            skipped += 1
    return {"added": added, "skipped": skipped}


@router.post("/bulk-json", response_model=list[ProxyResponse], status_code=201)
async def bulk_add_proxies_json(body: list[AddProxyRequest], mgr=Depends(get_proxy_manager)):
    """
    Add multiple proxies from a JSON array:
      [{"ip":"1.2.3.4","port":8080,"proxy_type":"http"}, ...]
    Returns the created proxy objects.
    """
    proxies = []
    for req in body:
        proxy = await mgr.add_proxy(ip=req.ip, port=req.port, proxy_type=req.proxy_type)
        proxies.append(ProxyResponse.from_orm(proxy))
    return proxies


@router.post("/spawn", response_model=list[ProxyResponse], status_code=201)
async def spawn_proxies(body: SpawnProxiesRequest, mgr=Depends(get_proxy_manager)):
    try:
        proxies = await mgr.spawn_proxies(
            provider=body.provider, count=body.count, region=body.region
        )
        return [ProxyResponse.from_orm(p) for p in proxies]
    except (ValueError, RuntimeError) as e:
        raise HTTPException(status_code=400, detail=str(e))


@router.post("/load-free", status_code=200)
async def load_free_proxies(mgr=Depends(get_proxy_manager)):
    """Trigger an immediate refresh of the configured free proxy list."""
    if mgr is None:
        raise HTTPException(status_code=503, detail="Proxy manager not initialised")
    settings = mgr._settings
    if not settings.proxy_free_list_url and not settings.proxy_free_list_file:
        raise HTTPException(
            status_code=400,
            detail="No free proxy list configured "
                   "(set PROXY_FREE_LIST_URL or PROXY_FREE_LIST_FILE)",
        )
    added = await mgr.load_free_proxies_now()
    return {"added": added}
