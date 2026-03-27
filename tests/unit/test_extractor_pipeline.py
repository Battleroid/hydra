"""Tests for ExtractionPipeline with mocked layers."""
from __future__ import annotations
from unittest.mock import AsyncMock, MagicMock, patch
import pytest

from hls_hydra.extractor.base import (
    DRMDetectedError, ExtractionFailedError, LayerUnsupportedError
)
from hls_hydra.extractor.models import (
    DRMInfo, ExtractionContext, ExtractionResult, StreamFormat
)
from hls_hydra.extractor.pipeline import ExtractionPipeline, LAYERS


def _make_result(stream_url: str = "https://cdn.example.com/stream.m3u8", drm: bool = False) -> ExtractionResult:
    return ExtractionResult(
        stream_url=stream_url,
        stream_format=StreamFormat.HLS,
        drm=DRMInfo(detected=drm, scheme="aes-128" if drm else ""),
        layer_used=0,
        extractor_name="mock",
    )


@pytest.mark.asyncio
async def test_layer0_plugin_match_short_circuits():
    """If Layer0 (site plugin) returns a result, subsequent layers should not be called."""
    mock_result = _make_result()

    # Patch all layer classes
    mock_layers = []
    for i, LayerClass in enumerate(LAYERS):
        m = MagicMock()
        instance = MagicMock()
        if i == 0:
            instance.extract = AsyncMock(return_value=mock_result)
        else:
            instance.extract = AsyncMock(return_value=None)
        instance.LAYER_NUM = i
        instance.NAME = f"mock_{i}"
        m.return_value = instance
        mock_layers.append((LayerClass, m))

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    layer_classes = [m for _, m in mock_layers]
    with patch("hls_hydra.extractor.pipeline.LAYERS", [m for m, _ in mock_layers]):
        # Rebuild with patched layer classes
        patched_layers = []
        for LayerClass, mock_cls in mock_layers:
            patched_layers.append(mock_cls)

        with patch("hls_hydra.extractor.pipeline.LAYERS", [mc.return_value.__class__ for mc in layer_classes]):
            pass

    # Simpler approach: mock the layer instances directly
    layer_instances = []
    for i in range(len(LAYERS)):
        inst = MagicMock()
        inst.LAYER_NUM = i
        inst.NAME = f"mock_{i}"
        if i == 0:
            inst.extract = AsyncMock(return_value=mock_result)
        else:
            inst.extract = AsyncMock(return_value=None)
        layer_instances.append(inst)

    mock_layer_classes = [MagicMock(return_value=inst) for inst in layer_instances]

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    with patch("hls_hydra.extractor.pipeline.LAYERS", mock_layer_classes):
        result = await pipeline.extract("http://example.com/video")

    assert result is mock_result
    # Layer 0 was called
    layer_instances[0].extract.assert_called_once()
    # Layer 1+ were not called
    for inst in layer_instances[1:]:
        inst.extract.assert_not_called()


@pytest.mark.asyncio
async def test_layer1_success_short_circuits():
    """If Layer1 returns a result, layers 2-6 should not be called."""
    mock_result = _make_result()

    layer_instances = []
    for i in range(len(LAYERS)):
        inst = MagicMock()
        inst.LAYER_NUM = i
        inst.NAME = f"mock_{i}"
        if i == 0:
            inst.extract = AsyncMock(return_value=None)
        elif i == 1:
            inst.extract = AsyncMock(return_value=mock_result)
        else:
            inst.extract = AsyncMock(return_value=None)
        layer_instances.append(inst)

    mock_layer_classes = [MagicMock(return_value=inst) for inst in layer_instances]

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    with patch("hls_hydra.extractor.pipeline.LAYERS", mock_layer_classes):
        result = await pipeline.extract("http://example.com/video")

    assert result is mock_result
    layer_instances[0].extract.assert_called_once()
    layer_instances[1].extract.assert_called_once()
    for inst in layer_instances[2:]:
        inst.extract.assert_not_called()


@pytest.mark.asyncio
async def test_drm_raises_immediately():
    """If any layer returns a result with drm.detected=True, DRMDetectedError is raised."""
    drm_result = _make_result(drm=True)

    layer_instances = []
    for i in range(len(LAYERS)):
        inst = MagicMock()
        inst.LAYER_NUM = i
        inst.NAME = f"mock_{i}"
        if i == 0:
            inst.extract = AsyncMock(return_value=drm_result)
        else:
            inst.extract = AsyncMock(return_value=None)
        layer_instances.append(inst)

    mock_layer_classes = [MagicMock(return_value=inst) for inst in layer_instances]

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    with patch("hls_hydra.extractor.pipeline.LAYERS", mock_layer_classes):
        with pytest.raises(DRMDetectedError):
            await pipeline.extract("http://example.com/video")


@pytest.mark.asyncio
async def test_all_layers_fail_raises():
    """If all layers return None, ExtractionFailedError is raised."""
    layer_instances = []
    for i in range(len(LAYERS)):
        inst = MagicMock()
        inst.LAYER_NUM = i
        inst.NAME = f"mock_{i}"
        inst.extract = AsyncMock(return_value=None)
        layer_instances.append(inst)

    mock_layer_classes = [MagicMock(return_value=inst) for inst in layer_instances]

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    with patch("hls_hydra.extractor.pipeline.LAYERS", mock_layer_classes):
        with pytest.raises(ExtractionFailedError):
            await pipeline.extract("http://example.com/video")


@pytest.mark.asyncio
async def test_layer_unsupported_continues():
    """LayerUnsupportedError from a layer should not stop the pipeline."""
    mock_result = _make_result()

    layer_instances = []
    for i in range(len(LAYERS)):
        inst = MagicMock()
        inst.LAYER_NUM = i
        inst.NAME = f"mock_{i}"
        if i == 0:
            inst.extract = AsyncMock(side_effect=LayerUnsupportedError("not available"))
        elif i == 1:
            inst.extract = AsyncMock(side_effect=LayerUnsupportedError("not available"))
        elif i == 2:
            inst.extract = AsyncMock(return_value=mock_result)
        else:
            inst.extract = AsyncMock(return_value=None)
        layer_instances.append(inst)

    mock_layer_classes = [MagicMock(return_value=inst) for inst in layer_instances]

    with patch("hls_hydra.extractor.plugins.load_plugins"):
        pipeline = ExtractionPipeline()

    with patch("hls_hydra.extractor.pipeline.LAYERS", mock_layer_classes):
        result = await pipeline.extract("http://example.com/video")

    assert result is mock_result
    layer_instances[0].extract.assert_called_once()
    layer_instances[1].extract.assert_called_once()
    layer_instances[2].extract.assert_called_once()
    for inst in layer_instances[3:]:
        inst.extract.assert_not_called()
