"""Layer 0: Site-specific plugin dispatcher."""
from hls_hydra.extractor.base import BaseExtractor, LayerUnsupportedError
from hls_hydra.extractor.models import ExtractionResult, ExtractionContext
import hls_hydra.extractor.plugins as plugin_registry


class Layer0SitePlugin(BaseExtractor):
    LAYER_NUM = 0
    NAME = "site_plugin"

    async def extract(self, url: str, ctx: ExtractionContext) -> ExtractionResult | None:
        plugin = plugin_registry.match(url)
        if plugin is None:
            return None
        result = await plugin.extract(url, ctx)
        if result:
            result.layer_used = self.LAYER_NUM
            result.extractor_name = f"plugin:{type(plugin).__name__}"
        return result
