"""FFmpeg-based segment assembler."""
from __future__ import annotations
import asyncio
import logging
import shutil
from pathlib import Path

logger = logging.getLogger(__name__)


class AssemblyError(Exception):
    pass


async def assemble(
    job_id: str,
    output_dir: Path,
    output_format: str = "mp4",
) -> Path:
    """
    Concatenate all .ts segment files for a job into a single output file.
    Uses ffmpeg concat demuxer for reliability with large segment counts.
    Returns the path to the assembled output file.
    """
    segs_dir = output_dir / job_id / "segs"
    if not segs_dir.exists():
        raise AssemblyError(f"Segments directory not found: {segs_dir}")

    # Collect segments in index order; accept .ts and common container formats
    _extensions = ("*.ts", "*.mp4", "*.m4v", "*.webm", "*.m4a")
    all_files: list[Path] = []
    for pattern in _extensions:
        all_files.extend(segs_dir.glob(pattern))
    seg_files = sorted(all_files, key=lambda p: int(p.stem))

    if not seg_files:
        raise AssemblyError(f"No segment files found in {segs_dir}")

    # Fast path: single non-TS file (e.g. direct MP4 download) — just move it.
    if len(seg_files) == 1 and seg_files[0].suffix != ".ts":
        src = seg_files[0]
        output_path = output_dir / job_id / f"output{src.suffix}"
        shutil.move(str(src), output_path)
        logger.info("Direct copy: %s (%d bytes)", output_path, output_path.stat().st_size)
        return output_path

    # FFmpeg concat for TS (HLS) segments
    concat_file = output_dir / job_id / "concat.txt"
    with open(concat_file, "w") as f:
        for seg in seg_files:
            escaped = str(seg.resolve()).replace("'", "'\\''")
            f.write(f"file '{escaped}'\n")

    output_path = output_dir / job_id / f"output.{output_format}"

    cmd = [
        "ffmpeg", "-y",
        "-f", "concat",
        "-safe", "0",
        "-i", str(concat_file),
        "-c", "copy",
        "-movflags", "+faststart",
        str(output_path),
    ]

    logger.info("Assembling %d segments → %s", len(seg_files), output_path)

    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    _, stderr = await proc.communicate()

    if proc.returncode != 0:
        raise AssemblyError(
            f"ffmpeg failed (code {proc.returncode}): {stderr.decode()[-500:]}"
        )

    logger.info("Assembly complete: %s (%d bytes)", output_path, output_path.stat().st_size)
    return output_path
