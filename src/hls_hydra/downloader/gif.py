"""GIF preview generation using ffmpeg palette method."""
from __future__ import annotations
import asyncio
import json
import logging
from pathlib import Path

logger = logging.getLogger(__name__)


async def generate(video_path: Path, gif_path: Path) -> None:
    """
    Generate a 4-second animated GIF preview and write it to gif_path.
    Raises RuntimeError if ffmpeg fails.
    """
    gif_path.parent.mkdir(parents=True, exist_ok=True)

    # Probe duration so we can skip into the video
    probe = await asyncio.create_subprocess_exec(
        "ffprobe", "-v", "quiet", "-print_format", "json",
        "-show_format", str(video_path),
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
    )
    stdout, _ = await probe.communicate()
    try:
        duration = float(json.loads(stdout)["format"]["duration"])
    except Exception:
        duration = 30.0

    # Start 15 % in (skips intros), capped at 30 s
    start = min(max(duration * 0.15, 1.0), 30.0)

    cmd = [
        "ffmpeg", "-y",
        "-ss", f"{start:.2f}",
        "-i", str(video_path),
        "-t", "4",
        "-vf", (
            "fps=10,scale=320:-1:flags=lanczos,"
            "split[s0][s1];[s0]palettegen=max_colors=64[p];[s1][p]paletteuse"
        ),
        "-loop", "0",
        str(gif_path),
    ]
    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    _, stderr = await proc.communicate()
    if proc.returncode != 0:
        raise RuntimeError(f"ffmpeg GIF failed: {stderr.decode()[-300:]}")
    logger.info("GIF preview saved: %s", gif_path)
