"""DigitalOcean Droplets spawner."""
from __future__ import annotations
import asyncio
import logging
from hls_hydra.proxy.spawner.base import CloudSpawner, BOOTSTRAP_SCRIPT
from hls_hydra.proxy.models import ProxyConfig

logger = logging.getLogger(__name__)


class DigitalOceanSpawner(CloudSpawner):
    async def spawn(self, count: int, region: str = "nyc3") -> list[ProxyConfig]:
        token = self._settings.do_api_token
        if not token:
            raise ValueError("DO_API_TOKEN not configured")
        try:
            import pydo
        except ImportError:
            raise RuntimeError("pydo not installed: pip install pydo")

        client = pydo.Client(token=token.get_secret_value())
        configs = []
        for i in range(count):
            resp = client.droplets.create(body={
                "name": f"hydra-proxy-{region}-{i}",
                "region": region,
                "size": "s-1vcpu-1gb",
                "image": "ubuntu-22-04-x64",
                "user_data": BOOTSTRAP_SCRIPT,
                "tags": ["hydra-proxy"],
            })
            droplet_id = resp["droplet"]["id"]
            # Poll until active
            ip = await self._wait_for_ip(client, droplet_id)
            configs.append(ProxyConfig(
                ip=ip, port=3128, proxy_type="http",
                cloud_provider="digitalocean",
                cloud_instance_id=str(droplet_id),
                region=region,
            ))
            logger.info("Spawned DO droplet %s at %s", droplet_id, ip)
        return configs

    async def _wait_for_ip(self, client, droplet_id: int, timeout: int = 120) -> str:
        for _ in range(timeout // 5):
            await asyncio.sleep(5)
            resp = client.droplets.get(droplet_id=droplet_id)
            networks = resp["droplet"]["networks"].get("v4", [])
            for net in networks:
                if net["type"] == "public":
                    return net["ip_address"]
        raise TimeoutError(f"Droplet {droplet_id} did not get an IP within {timeout}s")

    async def destroy(self, instance_ids: list[str]) -> None:
        token = self._settings.do_api_token
        if not token:
            return
        import pydo
        client = pydo.Client(token=token.get_secret_value())
        for iid in instance_ids:
            client.droplets.destroy(droplet_id=int(iid))
            logger.info("Destroyed DO droplet %s", iid)

    async def list_active(self) -> list[ProxyConfig]:
        token = self._settings.do_api_token
        if not token:
            return []
        import pydo
        client = pydo.Client(token=token.get_secret_value())
        resp = client.droplets.list(tag_name="hydra-proxy")
        result = []
        for d in resp.get("droplets", []):
            for net in d["networks"].get("v4", []):
                if net["type"] == "public":
                    result.append(ProxyConfig(
                        ip=net["ip_address"], port=3128,
                        cloud_provider="digitalocean",
                        cloud_instance_id=str(d["id"]),
                    ))
        return result
