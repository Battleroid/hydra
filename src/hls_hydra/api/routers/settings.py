"""Runtime settings endpoints — read and update key proxy settings without restart."""
from __future__ import annotations

import json
import logging
from pathlib import Path

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel

from hls_hydra.api.deps import get_proxy_manager
from hls_hydra.config import get_settings

logger = logging.getLogger(__name__)

router = APIRouter(prefix="/settings", tags=["settings"])

_PROXY_SOURCE_PREFS = {"free_first", "cloud_first", "balanced"}
_SPAWN_STRATEGIES    = {"round_robin", "least_used", "random", "priority"}

# Fields whose runtime values are persisted across restarts
_PERSISTENT_KEYS = {"output_template", "force_proxy"}
_OVERRIDES_FILE  = Path("./data/runtime_overrides.json")


def _load_overrides() -> dict:
    try:
        if _OVERRIDES_FILE.exists():
            return json.loads(_OVERRIDES_FILE.read_text())
    except Exception as exc:
        logger.warning("Could not read runtime overrides: %s", exc)
    return {}


def _save_overrides(s) -> None:
    try:
        _OVERRIDES_FILE.parent.mkdir(parents=True, exist_ok=True)
        existing = _load_overrides()
        for key in _PERSISTENT_KEYS:
            existing[key] = getattr(s, key)
        _OVERRIDES_FILE.write_text(json.dumps(existing, indent=2))
    except Exception as exc:
        logger.warning("Could not save runtime overrides: %s", exc)


def apply_runtime_overrides() -> None:
    """Apply persisted runtime overrides to the Settings singleton at startup."""
    overrides = _load_overrides()
    if not overrides:
        return
    s = get_settings()
    for key, val in overrides.items():
        if key in _PERSISTENT_KEYS and hasattr(s, key):
            try:
                setattr(s, key, val)
            except Exception as exc:
                logger.warning("Could not apply override %s=%r: %s", key, val, exc)
    logger.info("Applied %d runtime override(s) from %s", len(overrides), _OVERRIDES_FILE)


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

    # Persist the current state of all overrideable fields
    _save_overrides(s)

    s = get_settings()
    data = mgr.get_proxy_settings()
    data["output_template"] = s.output_template
    data["force_proxy"] = s.force_proxy
    return data
