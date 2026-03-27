"""Multi-layer extraction pipeline."""
from __future__ import annotations
import asyncio
import logging
from pathlib import Path

from hls_hydra.extractor.base import (
    BaseExtractor, DRMDetectedError, ExtractionFailedError, LayerUnsupportedError
)
from hls_hydra.extractor.models import ExtractionContext, ExtractionResult
from hls_hydra.extractor.layers.layer0_site_plugin import Layer0SitePlugin
from hls_hydra.extractor.layers.layer1_static import Layer1Static
from hls_hydra.extractor.layers.layer2_cdp import Layer2CDP
from hls_hydra.extractor.layers.layer3_js_hook import Layer3JSHook
from hls_hydra.extractor.layers.layer4_mitm import Layer4Mitm
from hls_hydra.extractor.layers.layer5_ytdlp import Layer5YtDlp
from hls_hydra.extractor.layers.layer6_hlsdl import Layer6HlsDl
import hls_hydra.extractor.plugins as plugin_registry

logger = logging.getLogger(__name__)

LAYERS: list[type[BaseExtractor]] = [
    Layer0SitePlugin,
    Layer1Static,
    Layer2CDP,
    Layer3JSHook,
    Layer4Mitm,
    Layer5YtDlp,
    Layer6HlsDl,
]


class ExtractionPipeline:
    def __init__(self, plugins_dir: Path | None = None):
        plugin_registry.load_plugins(plugins_dir)

    async def extract(self, url: str, config: dict | None = None) -> ExtractionResult:
        """
        Run the waterfall pipeline against a page URL.
        Returns the first successful ExtractionResult.
        Raises DRMDetectedError if DRM is found.
        Raises ExtractionFailedError if all layers fail.
        """
        ctx = ExtractionContext(page_url=url, config=config or {})
        errors = []

        for LayerClass in LAYERS:
            layer = LayerClass()
            try:
                logger.debug("Trying layer %d (%s) for %s", layer.LAYER_NUM, layer.NAME, url)
                result = await layer.extract(url, ctx)
                if result is not None:
                    if result.drm.detected:
                        raise DRMDetectedError(result.drm)
                    logger.info(
                        "Stream found by layer %d (%s): %s",
                        layer.LAYER_NUM, layer.NAME, result.stream_url
                    )
                    return result
            except DRMDetectedError:
                raise
            except LayerUnsupportedError as e:
                logger.debug("Layer %d unsupported: %s", layer.LAYER_NUM, e)
            except Exception as e:
                logger.warning("Layer %d (%s) error: %s", layer.LAYER_NUM, layer.NAME, e)
                errors.append(f"Layer {layer.LAYER_NUM} ({layer.NAME}): {e}")

        raise ExtractionFailedError(
            f"All extraction layers failed for {url}. Errors: {'; '.join(errors)}"
        )
