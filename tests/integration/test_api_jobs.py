"""Integration tests for job REST API."""
import pytest
import uuid
from httpx import AsyncClient, ASGITransport
from unittest.mock import AsyncMock, patch

from hls_hydra.api.app import create_app
from hls_hydra.db.engine import make_engine, make_session_factory
from hls_hydra.db.models import Base, JobStatus
from hls_hydra.api import deps


@pytest.fixture
async def app_client():
    """Create a test app with in-memory SQLite."""
    engine = make_engine("sqlite+aiosqlite:///:memory:")
    async with engine.begin() as conn:
        await conn.run_sync(Base.metadata.create_all)
    factory = make_session_factory(engine)

    app = create_app()
    # Override deps directly for testing
    deps.set_session_factory(factory)

    from hls_hydra.job.manager import JobManager
    from hls_hydra.proxy.manager import ProxyManager
    job_mgr = JobManager(session_factory=factory)
    proxy_mgr = ProxyManager(session_factory=factory)
    deps.set_job_manager(job_mgr)
    deps.set_proxy_manager(proxy_mgr)

    async with AsyncClient(transport=ASGITransport(app=app), base_url="http://test") as client:
        yield client

    await engine.dispose()


async def test_create_job_returns_201(app_client):
    resp = await app_client.post("/api/v1/jobs", json={"url": "https://example.com/video"})
    assert resp.status_code == 201
    data = resp.json()
    assert data["url"] == "https://example.com/video"
    assert data["status"] == "pending"
    assert "id" in data


async def test_list_jobs_returns_200(app_client):
    await app_client.post("/api/v1/jobs", json={"url": "https://example.com/v1"})
    await app_client.post("/api/v1/jobs", json={"url": "https://example.com/v2"})
    resp = await app_client.get("/api/v1/jobs")
    assert resp.status_code == 200
    assert len(resp.json()) >= 2


async def test_get_job_returns_404_for_missing(app_client):
    resp = await app_client.get(f"/api/v1/jobs/{uuid.uuid4()}")
    assert resp.status_code == 404


async def test_delete_job_returns_204(app_client):
    create = await app_client.post("/api/v1/jobs", json={"url": "https://example.com/del"})
    job_id = create.json()["id"]
    resp = await app_client.delete(f"/api/v1/jobs/{job_id}")
    assert resp.status_code == 204


async def test_start_done_job_returns_409(app_client):
    """Starting a job that is already done should return 409 Conflict."""
    create = await app_client.post("/api/v1/jobs", json={"url": "https://example.com/done"})
    job_id = create.json()["id"]
    # Manually set to done via DB
    from hls_hydra.api.deps import _session_factory
    from hls_hydra.db.repositories.job_repo import JobRepo
    async with _session_factory() as s:
        repo = JobRepo(s)
        await repo.update_status(uuid.UUID(job_id), JobStatus.DONE.value)
        await s.commit()
    resp = await app_client.post(f"/api/v1/jobs/{job_id}/start")
    assert resp.status_code == 409


async def test_health_endpoint(app_client):
    resp = await app_client.get("/api/v1/system/health")
    assert resp.status_code == 200
    assert resp.json()["status"] == "ok"
