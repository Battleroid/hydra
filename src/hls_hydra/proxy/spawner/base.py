"""Abstract base for cloud proxy spawners."""
from __future__ import annotations
from abc import ABC, abstractmethod
from hls_hydra.proxy.models import ProxyConfig

BOOTSTRAP_SCRIPT = """#!/bin/bash
set -e
apt-get update -qq
apt-get install -y -qq 3proxy
cat > /etc/3proxy.cfg << 'PROXYCFG'
nserver 8.8.8.8
nscache 65536
auth none
proxy -p3128 -n -a
PROXYCFG
systemctl enable 3proxy
systemctl start 3proxy || service 3proxy start
"""


class CloudSpawner(ABC):
    def __init__(self, settings):
        self._settings = settings

    @abstractmethod
    async def spawn(self, count: int, region: str) -> list[ProxyConfig]:
        """Create cloud VMs with 3proxy installed. Returns ProxyConfig list."""

    @abstractmethod
    async def destroy(self, instance_ids: list[str]) -> None:
        """Terminate cloud VMs by instance ID."""

    @abstractmethod
    async def list_active(self) -> list[ProxyConfig]:
        """Return currently running spawned proxy instances."""
