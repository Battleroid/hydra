"""Application configuration via pydantic-settings."""
from __future__ import annotations

import json
from functools import lru_cache
from pathlib import Path

from pydantic import SecretStr, field_validator
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", extra="ignore")

    # Database
    database_url: str = "sqlite+aiosqlite:///./data/hydra.db"

    # Download settings
    max_concurrent_segments: int = 8
    segment_timeout_seconds: int = 30
    max_retries_per_segment: int = 5
    output_dir: Path = Path("./data/jobs")

    # Proxy settings
    proxy_health_check_interval: int = 60
    proxy_max_failures: int = 3

    # Automatic proxy spawning
    # Set proxy_auto_spawn_provider to enable (e.g. "digitalocean", "aws", "gcp", "flyio")
    proxy_auto_spawn_provider: str | None = None
    proxy_auto_spawn_region: str = "us-east-1"
    proxy_auto_spawn_count: int = 2          # how many to spawn per trigger
    proxy_auto_spawn_min_healthy: int = 1    # spawn if healthy pool drops below this
    proxy_auto_spawn_failure_threshold: float = 0.4  # spawn more if segment failure rate exceeds this
    proxy_auto_teardown: bool = True         # destroy auto-spawned proxies when job finishes

    # Cloud provider credentials (optional)
    do_api_token: SecretStr | None = None
    aws_access_key_id: SecretStr | None = None
    aws_secret_access_key: SecretStr | None = None
    aws_region: str = "us-east-1"
    gcp_project_id: str | None = None
    flyio_api_token: SecretStr | None = None
    flyio_app_name: str | None = None

    # API settings
    api_host: str = "0.0.0.0"
    api_port: int = 8000
    cors_origins: list[str] = ["*"]

    # Plugin settings
    hydra_plugins_dir: Path | None = None

    @field_validator("cors_origins", mode="before")
    @classmethod
    def parse_cors_origins(cls, v: str | list[str]) -> list[str]:
        if isinstance(v, str):
            try:
                parsed = json.loads(v)
                if isinstance(parsed, list):
                    return parsed
            except (json.JSONDecodeError, ValueError):
                pass
            # Treat as comma-separated
            return [origin.strip() for origin in v.split(",") if origin.strip()]
        return v


@lru_cache(maxsize=1)
def get_settings() -> Settings:
    return Settings()
