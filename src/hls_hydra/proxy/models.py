"""Proxy domain models (separate from DB ORM models)."""
from __future__ import annotations
import dataclasses
import uuid
from datetime import datetime


@dataclasses.dataclass
class ProxyConfig:
    ip: str
    port: int
    proxy_type: str = "http"  # http or socks5
    cloud_provider: str | None = None
    cloud_instance_id: str | None = None
    region: str | None = None

    @property
    def url(self) -> str:
        return f"{self.proxy_type}://{self.ip}:{self.port}"


@dataclasses.dataclass
class HealthScore:
    proxy_id: uuid.UUID
    score: float  # 0.0 - 1.0
    successes: int
    failures: int
    last_checked: datetime | None = None


@dataclasses.dataclass
class LeaseInfo:
    lease_id: int
    job_id: uuid.UUID
    proxy_id: uuid.UUID
    proxy_url: str
    leased_at: datetime
