"""Site-specific plugin registry with auto-discovery."""
from __future__ import annotations
import fnmatch
import importlib
import importlib.util
import pkgutil
import sys
from pathlib import Path
from urllib.parse import urlparse

from hls_hydra.extractor.plugins.base_plugin import SitePlugin

_registry: list[SitePlugin] = []
_loaded = False


def _load_builtin_plugins() -> None:
    """Auto-discover all SitePlugin subclasses in this package."""
    package_dir = Path(__file__).parent
    for finder, module_name, _ in pkgutil.iter_modules([str(package_dir)]):
        if module_name.startswith("_") or module_name == "base_plugin":
            continue
        full_name = f"hls_hydra.extractor.plugins.{module_name}"
        if full_name not in sys.modules:
            importlib.import_module(full_name)


def _load_external_plugins(plugins_dir: Path) -> None:
    """Load .py files from a user-configured directory."""
    if not plugins_dir or not plugins_dir.is_dir():
        return
    for py_file in plugins_dir.glob("*.py"):
        spec = importlib.util.spec_from_file_location(py_file.stem, py_file)
        if spec and spec.loader:
            mod = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(mod)


def _collect_subclasses() -> list[SitePlugin]:
    """Gather all registered SitePlugin subclasses."""
    instances = []

    def _recurse(cls):
        for sub in cls.__subclasses__():
            if sub.HANDLES:
                instances.append(sub())
            _recurse(sub)

    _recurse(SitePlugin)
    return instances


def load_plugins(external_dir: Path | None = None) -> None:
    global _registry, _loaded
    _load_builtin_plugins()
    if external_dir:
        _load_external_plugins(external_dir)
    _registry = _collect_subclasses()
    _loaded = True


def match(url: str) -> SitePlugin | None:
    """Return the first plugin that handles this URL's hostname."""
    if not _loaded:
        load_plugins()
    hostname = urlparse(url).hostname or ""
    for plugin in _registry:
        for pattern in plugin.HANDLES:
            if fnmatch.fnmatch(hostname, pattern):
                return plugin
    return None
