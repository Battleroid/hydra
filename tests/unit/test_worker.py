"""Tests for the download_segment worker function."""
from __future__ import annotations

import asyncio
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock, patch

import httpx
import pytest
import respx

from hls_hydra.db.models import SegmentState
from hls_hydra.downloader.progress import ProgressTracker
from hls_hydra.downloader.worker import download_segment


def make_segment_repo():
    """Create a mocked SegmentRepo with async update_state."""
    repo = MagicMock()
    repo.update_state = AsyncMock()
    return repo


def make_tracker(total: int = 10) -> ProgressTracker:
    return ProgressTracker(job_id="test-job", total_segments=total)


@pytest.mark.asyncio
async def test_successful_download_writes_file(tmp_path):
    """Mock GET returns bytes → file created → segment marked done."""
    dest = tmp_path / "segs" / "000000.ts"
    seg_content = b"fake-ts-data" * 100
    url = "http://example.com/seg0.ts"

    repo = make_segment_repo()
    tracker = make_tracker()

    with respx.mock:
        respx.get(url).mock(return_value=httpx.Response(200, content=seg_content))
        result = await download_segment(
            segment_id=1,
            segment_index=0,
            url=url,
            dest_path=dest,
            headers={},
            proxy_url=None,
            timeout=10,
            max_retries=1,
            segment_repo=repo,
            tracker=tracker,
        )

    assert result is True
    assert dest.exists()
    assert dest.stat().st_size == len(seg_content)

    # Verify update_state was called with DONE
    calls = repo.update_state.call_args_list
    done_call = next(
        (c for c in calls if c.args[1] == SegmentState.DONE.value),
        None,
    )
    assert done_call is not None, f"Expected DONE call, got: {calls}"

    assert tracker.done == 1
    assert tracker.failed == 0


@pytest.mark.asyncio
async def test_skips_if_file_exists(tmp_path):
    """File already on disk → skip download → mark done."""
    dest = tmp_path / "segs" / "000001.ts"
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_bytes(b"already-downloaded-data")

    repo = make_segment_repo()
    tracker = make_tracker()

    with respx.mock:
        # No HTTP calls should be made
        result = await download_segment(
            segment_id=2,
            segment_index=1,
            url="http://example.com/seg1.ts",
            dest_path=dest,
            headers={},
            proxy_url=None,
            timeout=10,
            max_retries=1,
            segment_repo=repo,
            tracker=tracker,
        )

    assert result is True
    # HTTP should not have been called
    assert respx.calls.call_count == 0

    # State updated to DONE
    calls = repo.update_state.call_args_list
    assert any(c.args[1] == SegmentState.DONE.value for c in calls)
    assert tracker.done == 1


@pytest.mark.asyncio
async def test_failed_download_marks_failed(tmp_path):
    """httpx raises error → after retries → segment marked failed."""
    dest = tmp_path / "segs" / "000002.ts"
    url = "http://example.com/seg2.ts"

    repo = make_segment_repo()
    tracker = make_tracker()

    with respx.mock:
        respx.get(url).mock(side_effect=httpx.ConnectError("connection refused"))
        result = await download_segment(
            segment_id=3,
            segment_index=2,
            url=url,
            dest_path=dest,
            headers={},
            proxy_url=None,
            timeout=10,
            max_retries=1,  # only 1 attempt to keep test fast
            segment_repo=repo,
            tracker=tracker,
        )

    assert result is False
    assert not dest.exists() or dest.stat().st_size == 0

    calls = repo.update_state.call_args_list
    failed_call = next(
        (c for c in calls if c.args[1] == SegmentState.FAILED.value),
        None,
    )
    assert failed_call is not None, f"Expected FAILED call, got: {calls}"
    assert tracker.failed == 1


@pytest.mark.asyncio
async def test_proxy_url_passed_to_client(tmp_path):
    """proxy_url set → client receives proxy configuration."""
    dest = tmp_path / "segs" / "000003.ts"
    url = "http://example.com/seg3.ts"
    proxy_url = "http://proxy.example.com:8080"
    seg_content = b"proxy-routed-data"

    repo = make_segment_repo()
    tracker = make_tracker()

    created_clients = []

    original_init = httpx.AsyncClient.__init__

    def patched_init(self, *args, **kwargs):
        created_clients.append(kwargs.get("proxies"))
        original_init(self, *args, **kwargs)

    with respx.mock:
        respx.get(url).mock(return_value=httpx.Response(200, content=seg_content))
        with patch.object(httpx.AsyncClient, "__init__", patched_init):
            result = await download_segment(
                segment_id=4,
                segment_index=3,
                url=url,
                dest_path=dest,
                headers={},
                proxy_url=proxy_url,
                timeout=10,
                max_retries=1,
                segment_repo=repo,
                tracker=tracker,
            )

    assert result is True
    # At least one client was created with proxy config
    assert len(created_clients) > 0
    proxy_configs = [c for c in created_clients if c is not None]
    assert len(proxy_configs) > 0
    proxy_config = proxy_configs[0]
    assert proxy_url in proxy_config.values()
