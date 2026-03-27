"""GCP Compute Engine spawner."""
from __future__ import annotations
import asyncio
import logging
from hls_hydra.proxy.spawner.base import CloudSpawner, BOOTSTRAP_SCRIPT
from hls_hydra.proxy.models import ProxyConfig

logger = logging.getLogger(__name__)


class GCPSpawner(CloudSpawner):
    async def spawn(self, count: int, region: str = "us-central1-a") -> list[ProxyConfig]:
        project = self._settings.gcp_project_id
        if not project:
            raise ValueError("GCP_PROJECT_ID not configured")

        def _spawn_sync():
            from google.cloud import compute_v1
            client = compute_v1.InstancesClient()
            configs = []
            for i in range(count):
                name = f"hydra-proxy-{i}"
                instance = compute_v1.Instance(
                    name=name,
                    machine_type=f"zones/{region}/machineTypes/e2-micro",
                    disks=[compute_v1.AttachedDisk(
                        auto_delete=True, boot=True,
                        initialize_params=compute_v1.AttachedDiskInitializeParams(
                            source_image="projects/debian-cloud/global/images/family/debian-11"
                        )
                    )],
                    network_interfaces=[compute_v1.NetworkInterface(
                        access_configs=[compute_v1.AccessConfig(name="External NAT")]
                    )],
                    metadata=compute_v1.Metadata(items=[
                        compute_v1.Items(key="startup-script", value=BOOTSTRAP_SCRIPT)
                    ]),
                    labels={"hydra": "proxy"},
                )
                op = client.insert(project=project, zone=region, instance_resource=instance)
                op.result()  # wait
                inst = client.get(project=project, zone=region, instance=name)
                ip = inst.network_interfaces[0].access_configs[0].nat_i_p
                configs.append(ProxyConfig(
                    ip=ip, port=3128, proxy_type="http",
                    cloud_provider="gcp", cloud_instance_id=name, region=region,
                ))
                logger.info("Spawned GCP instance %s at %s", name, ip)
            return configs

        return await asyncio.get_event_loop().run_in_executor(None, _spawn_sync)

    async def destroy(self, instance_ids: list[str]) -> None:
        project = self._settings.gcp_project_id
        if not project:
            return
        def _destroy():
            from google.cloud import compute_v1
            client = compute_v1.InstancesClient()
            for iid in instance_ids:
                op = client.delete(project=project, zone="us-central1-a", instance=iid)
                op.result()
        await asyncio.get_event_loop().run_in_executor(None, _destroy)

    async def list_active(self) -> list[ProxyConfig]:
        return []
