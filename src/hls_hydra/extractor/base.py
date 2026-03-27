"""Base extractor ABC."""
from __future__ import annotations
from abc import ABC, abstractmethod
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext


class LayerUnsupportedError(Exception):
    """Raised when a layer cannot handle this URL at all."""


class ExtractionFailedError(Exception):
    """Raised when all layers fail to find a stream."""


class DRMDetectedError(Exception):
    """Raised when DRM is detected; job should be flagged and stopped."""
    def __init__(self, drm_info):
        super().__init__(f"DRM detected: {drm_info.scheme}")
        self.drm_info = drm_info


class BaseExtractor(ABC):
    LAYER_NUM: int = -1
    NAME: str = "base"

    @abstractmethod
    async def extract(
        self, url: str, ctx: ExtractionContext
    ) -> ExtractionResult | None:
        """
        Try to extract a stream from the given page URL.
        Returns ExtractionResult on success, None if this layer cannot find anything.
        Raises LayerUnsupportedError if the layer cannot run at all (e.g. missing dep).
        """
