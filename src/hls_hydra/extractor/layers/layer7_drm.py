"""DRM detection utilities."""
from __future__ import annotations
import re

from hls_hydra.extractor.models import DRMInfo


def check_m3u8_drm(content: str) -> DRMInfo:
    """Scan M3U8 playlist content for DRM markers."""
    if "#EXT-X-KEY" in content:
        match = re.search(r'#EXT-X-KEY:METHOD=([A-Z0-9-]+)', content)
        method = match.group(1) if match else "UNKNOWN"
        if method != "NONE":
            return DRMInfo(detected=True, scheme=method.lower(), details={"method": method})
    if "urn:mpeg:dash:mp4protection" in content or "ContentProtection" in content:
        return DRMInfo(detected=True, scheme="cenc")
    return DRMInfo(detected=False)


def check_mpd_drm(content: str) -> DRMInfo:
    """Scan MPD manifest content for ContentProtection elements."""
    if "ContentProtection" in content or "cenc" in content.lower():
        scheme = "widevine" if "widevine" in content.lower() else "cenc"
        return DRMInfo(detected=True, scheme=scheme)
    return DRMInfo(detected=False)


def check_yt_dlp_drm(info_dict: dict) -> DRMInfo:
    """Check yt-dlp info_dict for DRM markers."""
    if info_dict.get("is_drm_protected"):
        return DRMInfo(detected=True, scheme="unknown")
    formats = info_dict.get("formats", [])
    for fmt in formats:
        if fmt.get("has_drm") or "drm" in fmt.get("format_note", "").lower():
            return DRMInfo(detected=True, scheme="unknown")
    return DRMInfo(detected=False)
