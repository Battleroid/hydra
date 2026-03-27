"""DASH MPD parser using lxml."""
from __future__ import annotations
import re
from urllib.parse import urljoin

from lxml import etree

from hls_hydra.extractor.models import DRMInfo, SegmentInfo
from hls_hydra.extractor.layers.layer7_drm import check_mpd_drm

# DASH namespace
_NS = {
    "mpd": "urn:mpeg:dash:schema:mpd:2011",
    "cenc": "urn:mpeg:cenc:2013",
}

_ANY_NS_RE = re.compile(r'\{[^}]+\}')


def _strip_ns(tag: str) -> str:
    return _ANY_NS_RE.sub("", tag)


def _parse_duration_to_seconds(duration: str | None) -> float:
    """Convert ISO 8601 duration string (PT20S, PT1M30S, etc.) to seconds."""
    if not duration:
        return 0.0
    try:
        import isodate
        return isodate.parse_duration(duration).total_seconds()
    except Exception:
        pass
    # Fallback simple regex
    total = 0.0
    m = re.match(
        r"PT(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?",
        duration,
    )
    if m:
        h, mi, s = m.group(1), m.group(2), m.group(3)
        total += float(h or 0) * 3600
        total += float(mi or 0) * 60
        total += float(s or 0)
    return total


def _find_base_url(elem, inherited: str = "") -> str:
    """Walk up to find BaseURL elements, combining them."""
    base_url_elem = elem.find("{urn:mpeg:dash:schema:mpd:2011}BaseURL")
    if base_url_elem is not None and base_url_elem.text:
        return urljoin(inherited, base_url_elem.text.strip())
    return inherited


def parse_mpd(content: str, base_url: str = "") -> list[SegmentInfo]:
    """
    Parse MPD XML content and return a flat list of SegmentInfo objects.
    Selects the highest-bandwidth video Representation.
    Raises DRMDetectedError if ContentProtection is found.
    Raises ValueError if no segments found.
    """
    # DRM check on raw content
    drm = check_mpd_drm(content)
    if drm.detected:
        from hls_hydra.extractor.base import DRMDetectedError
        raise DRMDetectedError(drm)

    root = etree.fromstring(content.encode())

    # Collect all Period/AdaptationSet/Representation elements
    # Find best video representation
    best_rep = None
    best_bandwidth = -1
    best_adaptation = None
    best_period = None

    periods = root.findall("{urn:mpeg:dash:schema:mpd:2011}Period")
    if not periods:
        # Try without namespace
        periods = [e for e in root if _strip_ns(e.tag) == "Period"]

    for period in periods:
        adaptations = period.findall("{urn:mpeg:dash:schema:mpd:2011}AdaptationSet")
        if not adaptations:
            adaptations = [e for e in period if _strip_ns(e.tag) == "AdaptationSet"]

        for adaptation in adaptations:
            mime = adaptation.get("mimeType", "")
            # Only video
            if mime and "video" not in mime:
                continue

            representations = adaptation.findall("{urn:mpeg:dash:schema:mpd:2011}Representation")
            if not representations:
                representations = [e for e in adaptation if _strip_ns(e.tag) == "Representation"]

            for rep in representations:
                bw = int(rep.get("bandwidth", 0))
                if bw > best_bandwidth:
                    best_bandwidth = bw
                    best_rep = rep
                    best_adaptation = adaptation
                    best_period = period

    if best_rep is None:
        raise ValueError("No video representation found in MPD")

    # Build base URL chain
    mpd_base = _find_base_url(root, base_url)
    period_base = _find_base_url(best_period, mpd_base) if best_period is not None else mpd_base
    adapt_base = _find_base_url(best_adaptation, period_base) if best_adaptation is not None else period_base
    rep_base = _find_base_url(best_rep, adapt_base)

    segments = _extract_segments(best_rep, best_adaptation, rep_base)

    if not segments:
        raise ValueError(f"No segments found in MPD representation {best_rep.get('id', '?')}")

    return segments


def _extract_segments(
    rep: etree._Element,
    adaptation: etree._Element,
    base_url: str,
) -> list[SegmentInfo]:
    """Extract segments from a Representation element."""
    segments: list[SegmentInfo] = []

    # Try SegmentList first
    seg_list = _find_child(rep, "SegmentList") or _find_child(adaptation, "SegmentList")
    if seg_list is not None:
        timescale = int(seg_list.get("timescale", 1))
        duration_ticks = int(seg_list.get("duration", 0))
        duration_sec = duration_ticks / timescale if timescale else 0.0

        seg_urls = seg_list.findall("{urn:mpeg:dash:schema:mpd:2011}SegmentURL")
        if not seg_urls:
            seg_urls = [e for e in seg_list if _strip_ns(e.tag) == "SegmentURL"]

        for i, seg_url_elem in enumerate(seg_urls):
            media = seg_url_elem.get("media", "")
            full_url = urljoin(base_url, media) if media else base_url
            segments.append(SegmentInfo(index=i, url=full_url, duration=duration_sec))
        return segments

    # Try SegmentTemplate
    seg_tmpl = _find_child(rep, "SegmentTemplate") or _find_child(adaptation, "SegmentTemplate")
    if seg_tmpl is not None:
        return _segments_from_template(rep, adaptation, seg_tmpl, base_url)

    # Try BaseURL (single segment)
    base_url_elem = rep.find("{urn:mpeg:dash:schema:mpd:2011}BaseURL")
    if base_url_elem is not None and base_url_elem.text:
        url = urljoin(base_url, base_url_elem.text.strip())
        segments.append(SegmentInfo(index=0, url=url, duration=0.0))
        return segments

    # Single-URL fallback using the rep base_url
    if base_url:
        segments.append(SegmentInfo(index=0, url=base_url, duration=0.0))

    return segments


def _segments_from_template(
    rep: etree._Element,
    adaptation: etree._Element,
    tmpl: etree._Element,
    base_url: str,
) -> list[SegmentInfo]:
    """Build segment list from SegmentTemplate."""
    segments: list[SegmentInfo] = []
    timescale = int(tmpl.get("timescale", 1))
    media_template = tmpl.get("media", "")
    init_template = tmpl.get("initialization", "")
    start_number = int(tmpl.get("startNumber", 1))
    duration_ticks = tmpl.get("duration")
    rep_id = rep.get("id", "")
    bandwidth = rep.get("bandwidth", "")

    def _fill(template: str, number: int = 0, time: int = 0) -> str:
        t = template
        t = t.replace("$RepresentationID$", rep_id)
        t = t.replace("$Bandwidth$", bandwidth)
        if "$Number" in t:
            m = re.search(r'\$Number(%0(\d+)d)?\$', t)
            if m and m.group(1):
                fmt = m.group(1)
                t = re.sub(r'\$Number%0\d+d\$', f"{number:{fmt[1:]}}", t)
            else:
                t = t.replace("$Number$", str(number))
        if "$Time" in t:
            t = t.replace("$Time$", str(time))
        return t

    # SegmentTimeline
    timeline = tmpl.find("{urn:mpeg:dash:schema:mpd:2011}SegmentTimeline")
    if timeline is None:
        timeline_children = [e for e in tmpl if _strip_ns(e.tag) == "SegmentTimeline"]
        timeline = timeline_children[0] if timeline_children else None

    if timeline is not None:
        current_time = 0
        seg_index = 0
        s_elements = timeline.findall("{urn:mpeg:dash:schema:mpd:2011}S")
        if not s_elements:
            s_elements = [e for e in timeline if _strip_ns(e.tag) == "S"]

        for s in s_elements:
            t = s.get("t")
            if t is not None:
                current_time = int(t)
            d = int(s.get("d", 0))
            r = int(s.get("r", 0))

            for _ in range(r + 1):
                number = start_number + seg_index
                seg_url = urljoin(base_url, _fill(media_template, number=number, time=current_time))
                duration_sec = d / timescale if timescale else 0.0
                segments.append(SegmentInfo(index=seg_index, url=seg_url, duration=duration_sec))
                current_time += d
                seg_index += 1

        return segments

    # Duration-based template (fixed segment count)
    if duration_ticks:
        duration_sec = int(duration_ticks) / timescale if timescale else 0.0
        # We don't know total duration from representation alone — produce at least 1
        # In practice, caller should pass mediaPresentationDuration
        segments.append(SegmentInfo(
            index=0,
            url=urljoin(base_url, _fill(media_template, number=start_number)),
            duration=duration_sec,
        ))
        return segments

    # Initialization only — single media segment
    if init_template:
        init_url = urljoin(base_url, _fill(init_template))
        segments.append(SegmentInfo(index=0, url=init_url, duration=0.0))
    if media_template:
        seg_url = urljoin(base_url, _fill(media_template, number=start_number))
        segments.append(SegmentInfo(index=len(segments), url=seg_url, duration=0.0))

    return segments


def _find_child(elem: etree._Element, local_tag: str) -> etree._Element | None:
    """Find a direct child by local tag name (ignoring namespace)."""
    result = elem.find(f"{{urn:mpeg:dash:schema:mpd:2011}}{local_tag}")
    if result is not None:
        return result
    for child in elem:
        if _strip_ns(child.tag) == local_tag:
            return child
    return None
