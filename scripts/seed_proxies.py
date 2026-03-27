#!/usr/bin/env python3
"""Seed test proxies into the database."""
import asyncio
import sys
from hls_hydra.config import get_settings
from hls_hydra.db.engine import make_engine, make_session_factory
from hls_hydra.db.repositories.proxy_repo import ProxyRepository

async def main():
    engine = make_engine()
    factory = make_session_factory(engine)
    async with factory() as session:
        repo = ProxyRepository(session)
        for i, (ip, port) in enumerate([
            ("127.0.0.1", 3128),
            ("127.0.0.2", 3128),
        ]):
            proxy = await repo.create(ip=ip, port=port)
            print(f"Created proxy {proxy.id}: {ip}:{port}")
    await engine.dispose()

if __name__ == "__main__":
    asyncio.run(main())
