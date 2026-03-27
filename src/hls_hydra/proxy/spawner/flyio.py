"""Fly.io Machines API spawner."""
from __future__ import annotations
import asyncio
import logging
import httpx
from hls_hydra.proxy.spawner.base import CloudSpawner
from hls_hydra.proxy.models import ProxyConfig

logger = logging.getLogger(__name__)

MACHINES_API = "https://api.machines.dev/v1"


class FlyIOSpawner(CloudSpawner):
    def _headers(self) -> dict:
        token = self._settings.flyio_api_token
        if not token:
            raise ValueError("FLYIO_API_TOKEN not configured")
        return {"Authorization": f"Bearer {token.get_secret_value()}"}

    async def spawn(self, count: int, region: str = "iad") -> list[ProxyConfig]:
        app = self._settings.flyio_app_name
        if not app:
            raise ValueError("FLYIO_APP_NAME not configured")

        configs = []
        async with httpx.AsyncClient(headers=self._headers(), timeout=60) as client:
            for i in range(count):
                resp = await client.post(
                    f"{MACHINES_API}/apps/{app}/machines",
                    json={
                        "region": region,
                        "config": {
                            "image": "ghcr.io/battleroid/hls-hydra/fly-proxy:latest",
                            "services": [{"ports": [{"port": 3128}], "protocol": "tcp"}],
                        }
                    }
                )
                resp.raise_for_status()
                data = resp.json()
                machine_id = data.get("id", "")
                ip = data.get("private_ip", "")
                configs.append(ProxyConfig(
                    ip=ip, port=3128, proxy_type="http",
                    cloud_provider="flyio", cloud_instance_id=machine_id, region=region,
                ))
                logger.info("Spawned Fly.io machine %s", machine_id)
        return configs

    async def destroy(self, instance_ids: list[str]) -> None:
        app = self._settings.flyio_app_name
        if not app:
            return
        async with httpx.AsyncClient(headers=self._headers()) as client:
            for mid in instance_ids:
                await client.delete(f"{MACHINES_API}/apps/{app}/machines/{mid}")

    async def list_active(self) -> list[ProxyConfig]:
        app = self._settings.flyio_app_name
        if not app:
            return []
        async with httpx.AsyncClient(headers=self._headers()) as client:
            resp = await client.get(f"{MACHINES_API}/apps/{app}/machines")
            resp.raise_for_status()
            return [
                ProxyConfig(
                    ip=m.get("private_ip", ""), port=3128,
                    cloud_provider="flyio", cloud_instance_id=m["id"],
                )
                for m in resp.json()
                if m.get("state") == "started"
            ]
