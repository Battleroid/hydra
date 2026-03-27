"""Provider selection strategies for auto-spawning."""
from __future__ import annotations

import random
from abc import ABC, abstractmethod
from collections import Counter


class SpawnStrategy(ABC):
    """Choose which cloud provider to spawn proxies from next."""

    @abstractmethod
    def pick(self, providers: list[str], usage: dict[str, int]) -> str:
        """
        Select a provider to spawn from.

        Args:
            providers: ordered list of configured provider names
            usage: map of provider → number of currently active proxies spawned from it

        Returns:
            The chosen provider name.
        """


class RoundRobinStrategy(SpawnStrategy):
    """Cycle through providers in order, regardless of current usage."""

    def __init__(self):
        self._idx = 0

    def pick(self, providers: list[str], usage: dict[str, int]) -> str:
        chosen = providers[self._idx % len(providers)]
        self._idx += 1
        return chosen


class LeastUsedStrategy(SpawnStrategy):
    """Always pick the provider with the fewest active spawned proxies."""

    def pick(self, providers: list[str], usage: dict[str, int]) -> str:
        return min(providers, key=lambda p: usage.get(p, 0))


class RandomStrategy(SpawnStrategy):
    """Pick a random provider each time."""

    def pick(self, providers: list[str], usage: dict[str, int]) -> str:
        return random.choice(providers)


class PriorityStrategy(SpawnStrategy):
    """
    Use providers in explicit priority order (first in list = highest priority).
    Only advances to the next provider once the current one has >= threshold proxies.
    """

    def __init__(self, per_provider_soft_cap: int = 5):
        self._cap = per_provider_soft_cap

    def pick(self, providers: list[str], usage: dict[str, int]) -> str:
        for provider in providers:
            if usage.get(provider, 0) < self._cap:
                return provider
        # All providers at cap — fall back to least used
        return min(providers, key=lambda p: usage.get(p, 0))


STRATEGIES: dict[str, type[SpawnStrategy]] = {
    "round_robin": RoundRobinStrategy,
    "least_used": LeastUsedStrategy,
    "random": RandomStrategy,
    "priority": PriorityStrategy,
}


def make_strategy(name: str) -> SpawnStrategy:
    cls = STRATEGIES.get(name.lower())
    if cls is None:
        raise ValueError(
            f"Unknown spawn strategy {name!r}. "
            f"Valid options: {', '.join(STRATEGIES)}"
        )
    return cls()
