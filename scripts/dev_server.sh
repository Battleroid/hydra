#!/bin/bash
set -e
export DATABASE_URL="${DATABASE_URL:-sqlite+aiosqlite:///./data/hydra.db}"
mkdir -p data/jobs
alembic upgrade head
python -m hls_hydra
