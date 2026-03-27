"""Cloud spawner factory."""
from __future__ import annotations
from hls_hydra.proxy.spawner.base import CloudSpawner


class SpawnerFactory:
    @staticmethod
    def create(provider: str, settings) -> CloudSpawner:
        provider = provider.lower()
        if provider == "digitalocean":
            from hls_hydra.proxy.spawner.digitalocean import DigitalOceanSpawner
            return DigitalOceanSpawner(settings)
        elif provider == "aws":
            from hls_hydra.proxy.spawner.aws import AWSSpawner
            return AWSSpawner(settings)
        elif provider == "gcp":
            from hls_hydra.proxy.spawner.gcp import GCPSpawner
            return GCPSpawner(settings)
        elif provider in ("flyio", "fly"):
            from hls_hydra.proxy.spawner.flyio import FlyIOSpawner
            return FlyIOSpawner(settings)
        else:
            raise ValueError(f"Unknown cloud provider: {provider!r}")
