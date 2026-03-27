"""aria2c-based downloader for large single-file downloads.

Uses multiple parallel connections to the same server, dramatically speeding
up direct downloads (e.g. signed YouTube/CDN URLs) compared to a single
httpx connection.
"""
from __future__ import annotations
import asyncio
import logging
import re
import shutil
from collections.abc import Awaitable, Callable
from pathlib import Path

logger = logging.getLogger(__name__)

# Matches: (45%) inside aria2c progress lines
_PCT_RE = re.compile(r'\((\d+)%\)')
# Matches: 12.5MiB/70MiB  or  512KiB/70MiB etc.
_SIZE_RE = re.compile(
    r'([\d.]+)(GiB|MiB|KiB|B)/([\d.]+)(GiB|MiB|KiB|B)'
)
_UNIT = {"B": 1, "KiB": 1024, "MiB": 1_048_576, "GiB": 1_073_741_824}

ProgressCallback = Callable[[int, int, int], None | Awaitable[None]]
# signature: (pct: int, downloaded_bytes: int, total_bytes: int)


def is_available() -> bool:
    """Return True if aria2c is found on PATH."""
    return shutil.which("aria2c") is not None


def _to_bytes(val: str, unit: str) -> int:
    return int(float(val) * _UNIT.get(unit, 1))


async def download(
    url: str,
    dest: Path,
    *,
    headers: dict[str, str] | None = None,
    verify_ssl: bool = True,
    connections: int = 16,
    on_progress: ProgressCallback | None = None,
) -> None:
    """
    Download *url* to *dest* using aria2c with up to *connections* parallel
    byte-range requests against the same server.

    Raises RuntimeError if aria2c exits with a non-zero status or the output
    file is missing after the download.
    """
    dest.parent.mkdir(parents=True, exist_ok=True)

    cmd = [
        "aria2c",
        f"--max-connection-per-server={connections}",
        f"--split={connections}",
        "--min-split-size=1M",
        "--auto-file-renaming=false",
        "--quiet=false",
        "--summary-interval=1",
        f"--out={dest.name}",
        f"--dir={dest.parent}",
    ]

    if not verify_ssl:
        cmd.append("--check-certificate=false")

    for key, val in (headers or {}).items():
        cmd.extend(["--header", f"{key}: {val}"])

    cmd.append(url)
    logger.info("aria2c starting: %s → %s (×%d)", url[:80], dest, connections)

    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.STDOUT,
    )

    last_pct = -1

    async def _drain() -> None:
        nonlocal last_pct
        assert proc.stdout is not None
        while True:
            try:
                raw = await asyncio.wait_for(proc.stdout.readline(), timeout=10.0)
            except asyncio.TimeoutError:
                if proc.returncode is not None:
                    break
                continue
            if not raw:
                break
            line = raw.decode(errors="replace").strip()
            if not line:
                continue
            logger.debug("aria2c | %s", line)

            pct_m = _PCT_RE.search(line)
            if pct_m and on_progress:
                pct = int(pct_m.group(1))
                if pct != last_pct:
                    last_pct = pct
                    downloaded = total = 0
                    size_m = _SIZE_RE.search(line)
                    if size_m:
                        downloaded = _to_bytes(size_m.group(1), size_m.group(2))
                        total     = _to_bytes(size_m.group(3), size_m.group(4))
                    try:
                        result = on_progress(pct, downloaded, total)
                        if asyncio.isfuture(result) or asyncio.iscoroutine(result):
                            await result
                    except Exception:
                        pass

    await _drain()
    await proc.wait()

    if proc.returncode != 0:
        raise RuntimeError(f"aria2c exited with code {proc.returncode}")
    if not dest.exists():
        raise RuntimeError(f"aria2c finished but output not found: {dest}")

    logger.info("aria2c done: %s (%d bytes)", dest, dest.stat().st_size)
