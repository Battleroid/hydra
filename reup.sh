#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"

echo "==> Pulling latest..."
git pull --rebase

echo "==> Cleaning up stale containers..."
# Remove any containers with old naming schemes that would block the start
docker ps -a --filter "name=hls-hydra" --format "{{.Names}} {{.ID}}" | while read name id; do
    if [[ "$name" != "hls-hydra-hydra-1" ]]; then
        echo "    Removing stale container: $name ($id)"
        docker rm -f "$id"
    fi
done

echo "==> Building and starting stack..."
docker compose up --build -d

echo "==> Done. Logs:"
docker compose logs --tail=20
