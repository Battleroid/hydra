"""Tests for the FFmpeg-based segment assembler."""
from __future__ import annotations

import asyncio
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock, patch

import pytest

from hls_hydra.downloader.assembler import AssemblyError, assemble


def create_fake_segments(base: Path, job_id: str, count: int = 3) -> list[Path]:
    """Create fake .ts segment files in the expected directory structure."""
    segs_dir = base / job_id / "segs"
    segs_dir.mkdir(parents=True, exist_ok=True)
    files = []
    for i in range(count):
        p = segs_dir / f"{i:06d}.ts"
        p.write_bytes(b"fake-ts-content-%d" % i)
        files.append(p)
    return files


@pytest.mark.asyncio
async def test_concat_file_written_correctly(tmp_path):
    """Create 3 fake .ts files → concat.txt has correct format."""
    job_id = "test-job-concat"
    files = create_fake_segments(tmp_path, job_id, count=3)

    # Mock ffmpeg to succeed without actually running it
    mock_proc = MagicMock()
    mock_proc.returncode = 0
    mock_proc.communicate = AsyncMock(return_value=(b"", b""))

    # Also create the output file so stat() doesn't fail
    output_path = tmp_path / job_id / "output.mp4"

    async def fake_subprocess(*args, **kwargs):
        output_path.write_bytes(b"fake-mp4")
        return mock_proc

    with patch("asyncio.create_subprocess_exec", side_effect=fake_subprocess):
        await assemble(job_id, tmp_path)

    concat_file = tmp_path / job_id / "concat.txt"
    assert concat_file.exists(), "concat.txt was not created"

    content = concat_file.read_text()
    lines = [l for l in content.strip().splitlines() if l]
    assert len(lines) == 3, f"Expected 3 lines in concat.txt, got {len(lines)}"

    for i, line in enumerate(lines):
        assert line.startswith("file '"), f"Line {i} doesn't start with \"file '\": {line!r}"
        assert line.endswith("'"), f"Line {i} doesn't end with \"'\": {line!r}"
        assert f"{i:06d}.ts" in line, f"Line {i} missing segment filename: {line!r}"


@pytest.mark.asyncio
async def test_assembler_raises_if_no_segments(tmp_path):
    """Empty segs dir → AssemblyError."""
    job_id = "test-job-empty"
    segs_dir = tmp_path / job_id / "segs"
    segs_dir.mkdir(parents=True, exist_ok=True)

    with pytest.raises(AssemblyError, match="No segment files found"):
        await assemble(job_id, tmp_path)


@pytest.mark.asyncio
async def test_assembler_raises_if_dir_missing(tmp_path):
    """Nonexistent segs dir → AssemblyError."""
    job_id = "test-job-missing"
    # Do NOT create the directory

    with pytest.raises(AssemblyError, match="Segments directory not found"):
        await assemble(job_id, tmp_path)


@pytest.mark.asyncio
async def test_ffmpeg_command_structure(tmp_path):
    """mock asyncio.create_subprocess_exec → assert cmd contains correct ffmpeg flags."""
    job_id = "test-job-ffmpeg"
    create_fake_segments(tmp_path, job_id, count=2)

    captured_cmd = []
    output_path = tmp_path / job_id / "output.mp4"

    mock_proc = MagicMock()
    mock_proc.returncode = 0
    mock_proc.communicate = AsyncMock(return_value=(b"", b""))

    async def fake_subprocess(*args, **kwargs):
        captured_cmd.extend(args)
        output_path.write_bytes(b"fake-mp4")
        return mock_proc

    with patch("asyncio.create_subprocess_exec", side_effect=fake_subprocess):
        result = await assemble(job_id, tmp_path)

    assert result == output_path

    # Verify ffmpeg command structure
    assert captured_cmd[0] == "ffmpeg", f"First arg should be 'ffmpeg', got {captured_cmd[0]!r}"
    assert "-y" in captured_cmd, "Should have -y flag for overwrite"
    assert "-f" in captured_cmd, "Should have -f flag"
    concat_idx = captured_cmd.index("-f") + 1
    assert captured_cmd[concat_idx] == "concat", f"Expected 'concat', got {captured_cmd[concat_idx]!r}"
    assert "-safe" in captured_cmd, "Should have -safe flag"
    assert "0" in captured_cmd, "Should have safe=0"
    assert "-i" in captured_cmd, "Should have -i input flag"
    assert "-c" in captured_cmd, "Should have -c codec flag"
    copy_idx = captured_cmd.index("-c") + 1
    assert captured_cmd[copy_idx] == "copy", f"Expected 'copy', got {captured_cmd[copy_idx]!r}"
    assert str(output_path) in captured_cmd, "Output path should be in command"
