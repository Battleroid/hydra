"""Full job flow integration test using a local mock HLS server."""
import asyncio
import pytest
from pathlib import Path
from aiohttp import web


@pytest.fixture
async def mock_hls_server(tmp_path):
    """Serve a minimal 3-segment HLS playlist and TS files."""
    seg_content = b"\x47" * 188 * 10  # fake TS segments

    async def playlist(request):
        base = str(request.url).rsplit("/", 1)[0]
        content = (
            "#EXTM3U\n"
            "#EXT-X-VERSION:3\n"
            "#EXT-X-TARGETDURATION:2\n"
            "#EXT-X-MEDIA-SEQUENCE:0\n"
            "#EXTINF:2.0,\n"
            f"{base}/seg000.ts\n"
            "#EXTINF:2.0,\n"
            f"{base}/seg001.ts\n"
            "#EXTINF:2.0,\n"
            f"{base}/seg002.ts\n"
            "#EXT-X-ENDLIST\n"
        )
        return web.Response(text=content, content_type="application/vnd.apple.mpegurl")

    async def segment(request):
        return web.Response(body=seg_content, content_type="video/MP2T")

    app = web.Application()
    app.router.add_get("/playlist.m3u8", playlist)
    app.router.add_get("/seg{n}.ts", segment)

    runner = web.AppRunner(app)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", 0)
    await site.start()
    port = site._server.sockets[0].getsockname()[1]
    yield f"http://127.0.0.1:{port}/playlist.m3u8"
    await runner.cleanup()


async def test_full_job_downloads_all_segments(mock_hls_server, tmp_path):
    """End-to-end: parse HLS playlist → download 3 segments → all done."""
    from hls_hydra.extractor.parsers.m3u8_parser import fetch_and_parse
    from hls_hydra.extractor.models import SegmentInfo

    # Parse the playlist
    segments = await fetch_and_parse(mock_hls_server)
    assert len(segments) == 3

    # Download each segment
    import httpx
    for seg in segments:
        async with httpx.AsyncClient() as client:
            resp = await client.get(seg.url)
            assert resp.status_code == 200
            dest = tmp_path / f"seg{seg.index:06d}.ts"
            dest.write_bytes(resp.content)
            assert dest.stat().st_size > 0

    # Verify all 3 files exist
    ts_files = list(tmp_path.glob("*.ts"))
    assert len(ts_files) == 3


async def test_resume_logic_resets_stale_segments(session):
    """Stale 'downloading' segments are reset to 'pending' on startup."""
    import uuid
    from hls_hydra.db.models import JobStatus, SegmentState
    from hls_hydra.db.repositories.job_repo import JobRepo
    from hls_hydra.db.repositories.segment_repo import SegmentRepo
    from hls_hydra.extractor.models import SegmentInfo

    job_repo = JobRepo(session)
    seg_repo = SegmentRepo(session)

    job = await job_repo.create(url="https://example.com/test")
    await session.commit()

    segs = [SegmentInfo(index=i, url=f"https://cdn.example.com/seg{i}.ts") for i in range(5)]
    await seg_repo.bulk_create(job.id, segs)
    await session.commit()

    # Simulate crash: set 3 segments to 'downloading'
    all_segs = await seg_repo.get_all(job.id)
    for seg in all_segs[:3]:
        await seg_repo.update_state(seg.id, SegmentState.DOWNLOADING.value)
    await session.commit()

    # Reset stale
    count = await seg_repo.reset_stale_segments()
    await session.commit()
    assert count == 3

    # All should now be pending
    pending = await seg_repo.get_pending(job.id)
    assert len(pending) == 5
