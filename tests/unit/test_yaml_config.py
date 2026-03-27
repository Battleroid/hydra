"""Unit tests for YAML config flattening logic."""
from __future__ import annotations

import pytest

from hls_hydra.config import _flatten_yaml


def test_proxy_section():
    data = {
        "proxy": {
            "source_preference": "cloud_first",
            "spawn_strategy": "least_used",
            "health_check_interval": 120,
            "max_failures": 5,
        }
    }
    out = _flatten_yaml(data)
    assert out["proxy_source_preference"] == "cloud_first"
    assert out["proxy_spawn_strategy"] == "least_used"
    assert out["proxy_health_check_interval"] == 120
    assert out["proxy_max_failures"] == 5


def test_auto_spawn_section():
    data = {
        "proxy": {
            "auto_spawn": {
                "providers": ["digitalocean", "aws"],
                "region": "eu-west-1",
                "count": 3,
                "min_healthy": 2,
                "failure_threshold": 0.5,
                "teardown": False,
            }
        }
    }
    out = _flatten_yaml(data)
    assert out["proxy_auto_spawn_providers"] == ["digitalocean", "aws"]
    assert out["proxy_auto_spawn_region"] == "eu-west-1"
    assert out["proxy_auto_spawn_count"] == 3
    assert out["proxy_auto_spawn_min_healthy"] == 2
    assert out["proxy_auto_spawn_failure_threshold"] == 0.5
    assert out["proxy_auto_teardown"] is False


def test_budget_section():
    data = {"proxy": {"budget": {"soft_limit": 5, "hard_limit": 15}}}
    out = _flatten_yaml(data)
    assert out["proxy_budget_soft_limit"] == 5
    assert out["proxy_budget_hard_limit"] == 15


def test_free_list_section_sources():
    data = {
        "proxy": {
            "free_list": {
                "sources": ["http://example.com/proxies.txt", "/tmp/proxies.txt"],
                "check_before_add": False,
                "watch_interval": 120,
            }
        }
    }
    out = _flatten_yaml(data)
    assert out["proxy_free_list_sources"] == ["http://example.com/proxies.txt", "/tmp/proxies.txt"]
    assert out["proxy_free_list_check_before_add"] is False
    assert out["proxy_free_list_watch_interval"] == 120


def test_free_list_section_legacy_url_file():
    """Legacy url/file keys are merged into sources list for backwards compat."""
    data = {
        "proxy": {
            "free_list": {
                "url": "http://example.com/proxies.txt",
                "file": "/tmp/proxies.txt",
                "check_before_add": True,
            }
        }
    }
    out = _flatten_yaml(data)
    assert "http://example.com/proxies.txt" in out["proxy_free_list_sources"]
    assert "/tmp/proxies.txt" in out["proxy_free_list_sources"]
    assert out["proxy_free_list_check_before_add"] is True


def test_cloud_section():
    data = {
        "cloud": {
            "digitalocean": {"api_token": "dop_v1_abc"},
            "aws": {"access_key_id": "AKIA", "secret_access_key": "s3cr3t", "region": "eu-central-1"},
            "gcp": {"project_id": "my-project"},
            "flyio": {"api_token": "fly_abc", "app_name": "hydra"},
        }
    }
    out = _flatten_yaml(data)
    assert out["do_api_token"] == "dop_v1_abc"
    assert out["aws_access_key_id"] == "AKIA"
    assert out["aws_secret_access_key"] == "s3cr3t"
    assert out["aws_region"] == "eu-central-1"
    assert out["gcp_project_id"] == "my-project"
    assert out["flyio_api_token"] == "fly_abc"
    assert out["flyio_app_name"] == "hydra"


def test_api_section():
    data = {"api": {"host": "127.0.0.1", "port": 9000, "cors_origins": ["https://app.example.com"]}}
    out = _flatten_yaml(data)
    assert out["api_host"] == "127.0.0.1"
    assert out["api_port"] == 9000
    assert out["api_cors_origins"] == ["https://app.example.com"]


def test_download_section():
    data = {"download": {"max_concurrent_segments": 16, "output_dir": "/data/output"}}
    out = _flatten_yaml(data)
    assert out["max_concurrent_segments"] == 16
    assert out["output_dir"] == "/data/output"


def test_database_url_passthrough():
    data = {"database_url": "postgresql+asyncpg://user:pass@localhost/hydra"}
    out = _flatten_yaml(data)
    assert out["database_url"] == "postgresql+asyncpg://user:pass@localhost/hydra"


def test_unknown_keys_ignored():
    data = {"unknown_section": {"foo": "bar"}, "proxy": {"source_preference": "balanced"}}
    out = _flatten_yaml(data)
    assert "unknown_section" not in out
    assert out["proxy_source_preference"] == "balanced"


def test_empty_dict():
    assert _flatten_yaml({}) == {}


def test_yaml_config_source_missing_file(tmp_path, monkeypatch):
    """YamlConfigSource silently skips a missing config file."""
    monkeypatch.setenv("HYDRA_CONFIG", str(tmp_path / "nonexistent.yaml"))
    from hls_hydra.config import YamlConfigSource, Settings
    source = YamlConfigSource(Settings)
    assert source() == {}


def test_yaml_config_source_loads_file(tmp_path, monkeypatch):
    """YamlConfigSource reads and flattens a real YAML file."""
    cfg = tmp_path / "config.yaml"
    cfg.write_text("proxy:\n  source_preference: balanced\n  max_failures: 7\n")
    monkeypatch.setenv("HYDRA_CONFIG", str(cfg))
    from hls_hydra.config import YamlConfigSource, Settings
    source = YamlConfigSource(Settings)
    data = source()
    assert data["proxy_source_preference"] == "balanced"
    assert data["proxy_max_failures"] == 7
