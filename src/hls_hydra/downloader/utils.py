"""Shared downloader utilities."""
from __future__ import annotations
from urllib.parse import parse_qs, urlparse


def seg_ext(url: str) -> str:
    """Guess a file extension from a segment URL's mime query param or path suffix."""
    try:
        qs = parse_qs(urlparse(url).query)
        mime = (qs.get("mime") or [""])[0].lower()
        if "mp4" in mime:
            return "mp4"
        if "webm" in mime:
            return "webm"
        path = urlparse(url).path
        for ext in (".mp4", ".webm", ".m4v", ".m4a", ".ts"):
            if path.endswith(ext):
                return ext.lstrip(".")
    except Exception:
        pass
    return "ts"
