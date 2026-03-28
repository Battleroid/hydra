"""Runtime settings endpoints — read and update key proxy settings without restart."""
from __future__ import annotations

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel

from hls_hydra.api.deps import get_proxy_manager
from hls_hydra.config import get_settings

router = APIRouter(prefix="/settings", tags=["settings"])

_PROXY_SOURCE_PREFS = {"free_first", "cloud_first", "balanced"}
_SPAWN_STRATEGIES    = {"round_robin", "least_used", "random", "priority"}


class ProxySettings(BaseModel):
    proxy_source_preference: str | None = None
    proxy_spawn_strategy: str | None = None
    proxy_auto_spawn_providers: list[str] | None = None
    proxy_auto_spawn_region: str | None = None
    proxy_auto_spawn_count: int | None = None
    proxy_auto_spawn_min_healthy: int | None = None
    proxy_auto_spawn_failure_threshold: float | None = None
    proxy_auto_teardown: bool | None = None
    proxy_budget_soft_limit: int | None = None
    proxy_budget_hard_limit: int | None = None
    proxy_free_list_sources: list[str] | None = None
    proxy_free_list_check_before_add: bool | None = None
    proxy_free_list_watch_interval: int | None = None
    proxy_health_check_interval: int | None = None
    proxy_max_failures: int | None = None
    # Output / download behaviour
    output_template: str | None = None
    force_proxy: bool | None = None


@router.get("")
async def get_settings_endpoint(mgr=Depends(get_proxy_manager)):
    if mgr is None:
        raise HTTPException(status_code=503, detail="Proxy manager not initialised")
    s = get_settings()
    data = mgr.get_proxy_settings()
    data["output_template"] = s.output_template
    data["force_proxy"] = s.force_proxy
    return data


@router.patch("")
async def patch_settings(body: ProxySettings, mgr=Depends(get_proxy_manager)):
    if mgr is None:
        raise HTTPException(status_code=503, detail="Proxy manager not initialised")

    updates = body.model_dump(exclude_none=True)

    # Handle settings stored on app Settings singleton (not proxy manager)
    s = get_settings()
    if "output_template" in updates:
        s.output_template = updates.pop("output_template")
    if "force_proxy" in updates:
        s.force_proxy = updates.pop("force_proxy")

    if "proxy_source_preference" in updates:
        val = updates["proxy_source_preference"]
        if val not in _PROXY_SOURCE_PREFS:
            raise HTTPException(
                status_code=422,
                detail=f"proxy_source_preference must be one of {sorted(_PROXY_SOURCE_PREFS)}",
            )

    if "proxy_spawn_strategy" in updates:
        val = updates["proxy_spawn_strategy"]
        if val not in _SPAWN_STRATEGIES:
            raise HTTPException(
                status_code=422,
                detail=f"proxy_spawn_strategy must be one of {sorted(_SPAWN_STRATEGIES)}",
            )

    if updates:
        try:
            mgr.update_settings(**updates)
        except ValueError as exc:
            raise HTTPException(status_code=422, detail=str(exc))

    s = get_settings()
    data = mgr.get_proxy_settings()
    data["output_template"] = s.output_template
    data["force_proxy"] = s.force_proxy
    return data
