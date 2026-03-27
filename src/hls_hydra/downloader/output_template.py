"""yt-dlp-style output template resolver for final output paths."""
from __future__ import annotations
import re
import unicodedata
from datetime import datetime
from pathlib import Path
from urllib.parse import urlparse

_TOKEN_RE = re.compile(r"%\((\w+)\)s")
# Characters that are unsafe in path components across platforms
_UNSAFE_RE = re.compile(r'[<>:"/\\|?*\x00-\x1f]')


def _sanitize(s: str) -> str:
    """Normalize and strip characters unsafe for file/directory names."""
    s = unicodedata.normalize("NFKC", s)
    s = _UNSAFE_RE.sub("_", s)
    # Collapse repeated spaces, underscores, and dots; strip leading/trailing junk
    s = re.sub(r"[\s_]+", "_", s).strip("_. ")
    return s or "untitled"


def resolve(
    template: str,
    *,
    job_id: str,
    source_url: str,
    metadata: dict,
    ext: str,
    created_at: datetime | None = None,
) -> str:
    """
    Expand a yt-dlp-style output template into a relative path string.

    The result is intended to be joined with ``output_dir``:
        output_dir / resolve(template, ...)

    Supported tokens
    ----------------
    %(id)s          Job UUID (always safe to use as a path component)
    %(title)s       Video title, sanitized for filesystem use
    %(uploader)s    Uploader / channel name, sanitized
    %(domain)s      Hostname of the source URL (e.g. ``youtube.com``)
    %(ext)s         File extension without the leading dot (e.g. ``mp4``)
    %(format)s      Stream format label (``hls``, ``dash``, or ``direct``)
    %(date)s        Job creation date as ``YYYYMMDD``
    %(timestamp)s   Job creation time as a Unix timestamp string

    Unknown tokens are left as-is (pass-through).

    Examples
    --------
    ``%(title)s.%(ext)s``                → ``My_Video.mp4``
    ``%(uploader)s/%(title)s.%(ext)s``   → ``SomeChannel/My_Video.mp4``
    ``%(date)s/%(domain)s/%(id)s.%(ext)s``
    """
    domain = urlparse(source_url).hostname or "unknown"
    title = _sanitize(metadata.get("title", "") or job_id)
    uploader = _sanitize(
        metadata.get("uploader", "")
        or metadata.get("channel", "")
        or domain
    )
    ts = created_at or datetime.utcnow()
    date_str = ts.strftime("%Y%m%d")
    clean_ext = ext.lstrip(".")

    tokens: dict[str, str] = {
        "id": job_id,
        "title": title,
        "uploader": uploader,
        "domain": domain,
        "format": metadata.get("format", ""),
        "ext": clean_ext,
        "date": date_str,
        "timestamp": str(int(ts.timestamp())),
    }

    def _replace(m: re.Match) -> str:
        return tokens.get(m.group(1), m.group(0))

    return _TOKEN_RE.sub(_replace, template)
