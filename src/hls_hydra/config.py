"""
Application configuration.

Priority order (highest → lowest):
  1. Environment variables / .env file
  2. config.yaml (path from HYDRA_CONFIG env var, default: ./config.yaml)
  3. Built-in defaults

YAML keys use a clean nested structure; see config.yaml.example for reference.
"""
from __future__ import annotations

import json
import os
from functools import lru_cache
from pathlib import Path
from typing import Any

from pydantic import SecretStr, field_validator, model_validator
from pydantic_settings import BaseSettings, PydanticBaseSettingsSource, SettingsConfigDict


# ---------------------------------------------------------------------------
# YAML config source
# ---------------------------------------------------------------------------

def _flatten_yaml(data: dict) -> dict:
    """
    Convert the nested config.yaml structure into the flat key names used by
    pydantic-settings (same names as environment variables, lowercased).
    """
    out: dict[str, Any] = {}

    def pick(src: dict, *keys: str, prefix: str = "") -> None:
        for k in keys:
            if k in src:
                out[f"{prefix}{k}" if prefix else k] = src[k]

    # Top-level passthrough
    pick(data, "database_url")

    # download:
    if "download" in data:
        pick(data["download"],
             "max_concurrent_segments", "segment_timeout_seconds",
             "max_retries_per_segment", "output_dir", "temp_dir", "previews_dir",
             "extraction_timeout_seconds", "force_proxy")

    # proxy:
    if "proxy" in data:
        p = data["proxy"]
        pick(p, "source_preference", "spawn_strategy",
             "health_check_interval", "max_failures", prefix="proxy_")

        if "auto_spawn" in p:
            a = p["auto_spawn"]
            for yaml_k, flat_k in {
                "providers":          "proxy_auto_spawn_providers",
                "region":             "proxy_auto_spawn_region",
                "count":              "proxy_auto_spawn_count",
                "min_healthy":        "proxy_auto_spawn_min_healthy",
                "failure_threshold":  "proxy_auto_spawn_failure_threshold",
                "teardown":           "proxy_auto_teardown",
            }.items():
                if yaml_k in a:
                    out[flat_k] = a[yaml_k]

        if "budget" in p:
            b = p["budget"]
            if "soft_limit" in b: out["proxy_budget_soft_limit"] = b["soft_limit"]
            if "hard_limit" in b: out["proxy_budget_hard_limit"] = b["hard_limit"]

        if "free_list" in p:
            fl = p["free_list"]
            # sources: list, or legacy single url/file keys merged together
            sources: list[str] = list(fl.get("sources") or [])
            if "url"  in fl and fl["url"]  and fl["url"]  not in sources: sources.append(fl["url"])
            if "file" in fl and fl["file"] and fl["file"] not in sources: sources.append(fl["file"])
            if sources:
                out["proxy_free_list_sources"] = sources
            if "check_before_add"  in fl: out["proxy_free_list_check_before_add"]  = fl["check_before_add"]
            if "watch_interval"    in fl: out["proxy_free_list_watch_interval"]    = fl["watch_interval"]

    # jobs:
    if "jobs" in data:
        pick(data["jobs"],
             "watchdog_interval_seconds",
             prefix="job_")

    # cloud:
    if "cloud" in data:
        c = data["cloud"]
        if "digitalocean" in c and "api_token" in c["digitalocean"]:
            out["do_api_token"] = c["digitalocean"]["api_token"]
        if "aws" in c:
            pick(c["aws"], "access_key_id", "secret_access_key", "region", prefix="aws_")
        if "gcp" in c and "project_id" in c["gcp"]:
            out["gcp_project_id"] = c["gcp"]["project_id"]
        if "flyio" in c:
            if "api_token" in c["flyio"]: out["flyio_api_token"] = c["flyio"]["api_token"]
            if "app_name"  in c["flyio"]: out["flyio_app_name"]  = c["flyio"]["app_name"]

    # api:
    if "api" in data:
        pick(data["api"], "host", "port", "cors_origins", prefix="api_")

    # plugins:
    if "plugins" in data and "dir" in data["plugins"]:
        out["hydra_plugins_dir"] = data["plugins"]["dir"]

    return out


class YamlConfigSource(PydanticBaseSettingsSource):
    """Load settings from a YAML file, with lower priority than env / .env."""

    def __init__(self, settings_cls):
        super().__init__(settings_cls)
        self._data: dict[str, Any] = {}

        config_path = Path(os.environ.get("HYDRA_CONFIG", "config.yaml"))
        if config_path.exists():
            try:
                import yaml  # type: ignore[import-untyped]
                raw = yaml.safe_load(config_path.read_text()) or {}
                self._data = _flatten_yaml(raw)
            except Exception as exc:
                import logging
                logging.getLogger(__name__).warning(
                    "Could not load %s: %s", config_path, exc
                )

    def get_field_value(self, field, field_name):  # type: ignore[override]
        return self._data.get(field_name), field_name, False

    def __call__(self) -> dict[str, Any]:
        return {k: v for k, v in self._data.items() if v is not None}


# ---------------------------------------------------------------------------
# Settings model
# ---------------------------------------------------------------------------

class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", extra="ignore")

    # Database
    database_url: str = "sqlite+aiosqlite:///./data/hydra.db"

    # Download settings
    max_concurrent_segments: int = 8
    segment_timeout_seconds: int = 30
    max_retries_per_segment: int = 5
    output_dir: Path = Path("./data/jobs")
    temp_dir: Path = Path("./data/tmp")
    previews_dir: Path = Path("./data/previews")
    # Job execution timeouts and watchdog
    extraction_timeout_seconds: int = 300    # max time for extract+parse phase
    job_watchdog_interval_seconds: int = 60  # how often watchdog runs (seconds)
    # Force all downloads through the proxy pool (including direct/signed URLs)
    force_proxy: bool = False
    # yt-dlp-style output path template, relative to output_dir.
    # Tokens: %(id)s %(title)s %(uploader)s %(domain)s %(ext)s %(date)s %(timestamp)s %(format)s
    output_template: str = "%(domain)s/%(id)s_%(title)s.%(ext)s"

    # Proxy settings
    proxy_health_check_interval: int = 60
    proxy_max_failures: int = 3

    # Automatic proxy spawning
    proxy_auto_spawn_providers: list[str] = []
    proxy_auto_spawn_region: str = "us-east-1"
    proxy_auto_spawn_count: int = 2
    proxy_auto_spawn_min_healthy: int = 1
    proxy_auto_spawn_failure_threshold: float = 0.4
    proxy_auto_teardown: bool = True

    # Provider selection strategy: round_robin | least_used | random | priority
    proxy_spawn_strategy: str = "round_robin"

    # Proxy budget (cloud only; 0 = unlimited)
    proxy_budget_soft_limit: int = 10
    proxy_budget_hard_limit: int = 20

    # Free / public proxy list — accepts multiple sources (URLs and/or file paths)
    proxy_free_list_sources: list[str] = []
    proxy_free_list_check_before_add: bool = True
    # How often (seconds) to check sources for changes and reload; 0 = disabled
    proxy_free_list_watch_interval: int = 300

    # Source preference: free_first | cloud_first | balanced
    proxy_source_preference: str = "free_first"

    # Cloud provider credentials
    do_api_token: SecretStr | None = None
    aws_access_key_id: SecretStr | None = None
    aws_secret_access_key: SecretStr | None = None
    aws_region: str = "us-east-1"
    gcp_project_id: str | None = None
    flyio_api_token: SecretStr | None = None
    flyio_app_name: str | None = None

    # API
    api_host: str = "0.0.0.0"
    api_port: int = 8000
    cors_origins: list[str] = ["*"]

    # Plugins
    hydra_plugins_dir: Path | None = None

    # ------------------------------------------------------------------
    # Validators
    # ------------------------------------------------------------------

    @field_validator("proxy_free_list_sources", mode="before")
    @classmethod
    def parse_free_list_sources(cls, v) -> list[str]:
        if isinstance(v, str):
            try:
                parsed = json.loads(v)
                if isinstance(parsed, list):
                    return [s.strip() for s in parsed if s.strip()]
            except (json.JSONDecodeError, ValueError):
                pass
            return [s.strip() for s in v.split(",") if s.strip()]
        return v or []

    @model_validator(mode="before")
    @classmethod
    def _merge_legacy_free_list_env(cls, data: dict) -> dict:
        """Accept old PROXY_FREE_LIST_URL / PROXY_FREE_LIST_FILE env vars for backwards compat."""
        if not isinstance(data, dict):
            return data
        sources = list(data.get("proxy_free_list_sources") or [])
        for key in ("proxy_free_list_url", "proxy_free_list_file"):
            val = data.pop(key, None)
            if val and str(val) not in sources:
                sources.append(str(val))
        if sources:
            data["proxy_free_list_sources"] = sources
        return data

    @field_validator("proxy_source_preference")
    @classmethod
    def validate_source_preference(cls, v: str) -> str:
        allowed = {"free_first", "cloud_first", "balanced"}
        if v not in allowed:
            raise ValueError(f"proxy_source_preference must be one of {allowed}, got {v!r}")
        return v

    @field_validator("proxy_auto_spawn_providers", mode="before")
    @classmethod
    def parse_providers(cls, v) -> list[str]:
        if isinstance(v, str):
            try:
                parsed = json.loads(v)
                if isinstance(parsed, list):
                    return [p.strip() for p in parsed if p.strip()]
            except (json.JSONDecodeError, ValueError):
                pass
            return [p.strip() for p in v.split(",") if p.strip()]
        return v

    @field_validator("cors_origins", mode="before")
    @classmethod
    def parse_cors_origins(cls, v) -> list[str]:
        if isinstance(v, str):
            try:
                parsed = json.loads(v)
                if isinstance(parsed, list):
                    return parsed
            except (json.JSONDecodeError, ValueError):
                pass
            return [o.strip() for o in v.split(",") if o.strip()]
        return v

    # ------------------------------------------------------------------
    # Custom settings source chain: env > .env > config.yaml > defaults
    # ------------------------------------------------------------------

    @classmethod
    def settings_customise_sources(
        cls,
        settings_cls,
        init_settings,
        env_settings,
        dotenv_settings,
        **_kwargs,
    ):
        return (init_settings, env_settings, dotenv_settings, YamlConfigSource(settings_cls))


# ---------------------------------------------------------------------------

@lru_cache(maxsize=1)
def get_settings() -> Settings:
    return Settings()
