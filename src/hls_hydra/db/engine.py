"""Async SQLAlchemy engine and session factory."""
from __future__ import annotations

import logging
from collections.abc import AsyncGenerator

from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from hls_hydra.config import get_settings

logger = logging.getLogger(__name__)

# New columns to add idempotently on startup (table, column, type, default)
_MISSING_COLUMNS: list[tuple[str, str, str, str]] = [
    ("jobs", "total_segments", "INTEGER", "0"),
    ("jobs", "segments_done", "INTEGER", "0"),
    ("jobs", "total_bytes", "INTEGER", "0"),
    ("jobs", "avg_speed_bps", "INTEGER", "0"),
    ("jobs", "peak_speed_bps", "INTEGER", "0"),
    ("jobs", "hidden", "INTEGER", "0"),
]


def make_engine(database_url: str | None = None):
    url = database_url or get_settings().database_url
    return create_async_engine(url, echo=False)


def make_session_factory(engine) -> async_sessionmaker[AsyncSession]:
    return async_sessionmaker(engine, expire_on_commit=False)


async def get_session(session_factory) -> AsyncGenerator[AsyncSession, None]:
    async with session_factory() as session:
        yield session


async def add_missing_columns(engine) -> None:
    """Idempotent ALTER TABLE for new columns on existing SQLite databases."""
    async with engine.begin() as conn:
        for table, column, col_type, default in _MISSING_COLUMNS:
            try:
                await conn.execute(
                    text(f"ALTER TABLE {table} ADD COLUMN {column} {col_type} DEFAULT {default}")
                )
                logger.info("Added column %s.%s", table, column)
            except Exception:
                # Column already exists — expected on repeat startups
                pass
