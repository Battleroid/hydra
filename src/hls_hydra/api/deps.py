"""FastAPI dependency injection."""
from __future__ import annotations
from typing import AsyncGenerator

from sqlalchemy.ext.asyncio import AsyncSession

# These will be set during app startup
_session_factory = None
_job_manager = None
_proxy_manager = None


def set_session_factory(factory):
    global _session_factory
    _session_factory = factory


def set_job_manager(manager):
    global _job_manager
    _job_manager = manager


def set_proxy_manager(manager):
    global _proxy_manager
    _proxy_manager = manager


async def get_db() -> AsyncGenerator[AsyncSession, None]:
    async with _session_factory() as session:
        yield session


def get_job_manager():
    return _job_manager


def get_proxy_manager():
    return _proxy_manager
