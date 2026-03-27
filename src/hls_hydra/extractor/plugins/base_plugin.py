"""Base class for all site-specific plugins."""
from __future__ import annotations
from abc import ABC, abstractmethod
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext


class SitePlugin(ABC):
    """
    Override this to add custom extraction logic for a specific site.

    Place your plugin file in the plugins/ directory (it will be auto-discovered),
    or in the directory specified by HYDRA_PLUGINS_DIR environment variable.

    Example:
        class MySitePlugin(SitePlugin):
            HANDLES = ["mysite.com", "www.mysite.com"]

            async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
                # custom logic here
                return ExtractionResult(stream_url="https://...", ...)
    """
    HANDLES: list[str] = []  # hostname patterns, supports fnmatch wildcards

    @abstractmethod
    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult:
        """Extract stream info from the given page URL."""
