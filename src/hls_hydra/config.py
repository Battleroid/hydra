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
    # Comma-separated list of cloud providers to enable (digitalocean, aws, gcp, flyio).
    # Single value also accepted: proxy_auto_spawn_providers=digitalocean
    proxy_auto_spawn_providers: list[str] = []
    proxy_auto_spawn_region: str = "us-east-1"
    proxy_auto_spawn_count: int = 2          # how many to spawn per trigger
    proxy_auto_spawn_min_healthy: int = 1    # spawn if healthy pool drops below this
    proxy_auto_spawn_failure_threshold: float = 0.4  # spawn more if segment failure rate exceeds this
    proxy_auto_teardown: bool = True         # destroy auto-spawned proxies when job finishes

    # Provider selection strategy: round_robin | least_used | random | priority
    proxy_spawn_strategy: str = "round_robin"

    # Proxy budget limits (cloud spawning only; 0 = unlimited)
    proxy_budget_soft_limit: int = 10  # warn and stop spawning when active cloud proxies reach this
    proxy_budget_hard_limit: int = 20  # absolute max; never exceed this

    # Free / public proxy list (loaded at startup and/or on demand)
    proxy_free_list_url: str | None = None   # HTTP(S) URL to a plain ip:port list
    proxy_free_list_file: Path | None = None # Local file path to a plain ip:port list
    proxy_free_list_check_before_add: bool = True  # health-check entries before adding

    # Source preference when both free and cloud providers are configured.
    #   free_first  – exhaust free proxies before touching cloud budget
    #   cloud_first – spawn cloud immediately; ignore free list during auto-spawn
    #   balanced    – run free-list refresh and cloud spawn concurrently
    proxy_source_preference: str = "free_first"

    @field_validator("proxy_source_preference")
    @classmethod
    def validate_source_preference(cls, v: str) -> str:
        allowed = {"free_first", "cloud_first", "balanced"}
        if v not in allowed:
            raise ValueError(
                f"proxy_source_preference must be one of {allowed}, got {v!r}"
            )
        return v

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

    @field_validator("proxy_auto_spawn_providers", mode="before")
    @classmethod
    def parse_providers(cls, v: str | list[str]) -> list[str]:
        if isinstance(v, str):
            try:
                import json
                parsed = json.loads(v)
                if isinstance(parsed, list):
                    return [p.strip() for p in parsed if p.strip()]
            except (json.JSONDecodeError, ValueError):
                pass
            return [p.strip() for p in v.split(",") if p.strip()]
        return v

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
