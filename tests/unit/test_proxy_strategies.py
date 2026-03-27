"""Unit tests for proxy provider selection strategies."""
from __future__ import annotations

import pytest

from hls_hydra.proxy.strategies import (
    LeastUsedStrategy,
    PriorityStrategy,
    RandomStrategy,
    RoundRobinStrategy,
    make_strategy,
)


PROVIDERS = ["digitalocean", "aws", "gcp"]


class TestRoundRobinStrategy:
    def test_cycles_in_order(self):
        s = RoundRobinStrategy()
        usage: dict[str, int] = {}
        results = [s.pick(PROVIDERS, usage) for _ in range(6)]
        assert results == [
            "digitalocean", "aws", "gcp",
            "digitalocean", "aws", "gcp",
        ]

    def test_single_provider(self):
        s = RoundRobinStrategy()
        for _ in range(5):
            assert s.pick(["aws"], {}) == "aws"

    def test_usage_does_not_affect_choice(self):
        s = RoundRobinStrategy()
        # Heavily favour one provider in usage — should still cycle
        usage = {"digitalocean": 100, "aws": 0, "gcp": 0}
        assert s.pick(PROVIDERS, usage) == "digitalocean"
        assert s.pick(PROVIDERS, usage) == "aws"


class TestLeastUsedStrategy:
    def test_picks_least_used(self):
        s = LeastUsedStrategy()
        usage = {"digitalocean": 5, "aws": 2, "gcp": 7}
        assert s.pick(PROVIDERS, usage) == "aws"

    def test_ties_resolved_by_list_order(self):
        s = LeastUsedStrategy()
        usage: dict[str, int] = {}
        # All at 0 — min() on list returns first in original ordering
        result = s.pick(PROVIDERS, usage)
        assert result == "digitalocean"

    def test_unknown_provider_defaults_to_zero(self):
        s = LeastUsedStrategy()
        usage = {"digitalocean": 3}  # aws and gcp not in usage — treated as 0
        assert s.pick(PROVIDERS, usage) in ("aws", "gcp")


class TestRandomStrategy:
    def test_returns_valid_provider(self):
        s = RandomStrategy()
        for _ in range(50):
            assert s.pick(PROVIDERS, {}) in PROVIDERS

    def test_single_provider(self):
        s = RandomStrategy()
        assert s.pick(["flyio"], {}) == "flyio"

    def test_produces_variety(self):
        s = RandomStrategy()
        results = {s.pick(PROVIDERS, {}) for _ in range(100)}
        assert len(results) > 1  # very unlikely to always return the same one


class TestPriorityStrategy:
    def test_picks_first_under_cap(self):
        s = PriorityStrategy(per_provider_soft_cap=5)
        usage = {"digitalocean": 3, "aws": 0, "gcp": 0}
        assert s.pick(PROVIDERS, usage) == "digitalocean"

    def test_advances_when_first_at_cap(self):
        s = PriorityStrategy(per_provider_soft_cap=5)
        usage = {"digitalocean": 5, "aws": 2, "gcp": 0}
        assert s.pick(PROVIDERS, usage) == "aws"

    def test_fallback_to_least_used_when_all_at_cap(self):
        s = PriorityStrategy(per_provider_soft_cap=5)
        usage = {"digitalocean": 5, "aws": 8, "gcp": 6}
        # All at or above cap — falls back to min
        assert s.pick(PROVIDERS, usage) == "digitalocean"

    def test_empty_usage_picks_first(self):
        s = PriorityStrategy(per_provider_soft_cap=5)
        assert s.pick(PROVIDERS, {}) == "digitalocean"


class TestMakeStrategy:
    @pytest.mark.parametrize("name,expected_type", [
        ("round_robin", RoundRobinStrategy),
        ("least_used", LeastUsedStrategy),
        ("random", RandomStrategy),
        ("priority", PriorityStrategy),
        ("ROUND_ROBIN", RoundRobinStrategy),  # case-insensitive
    ])
    def test_factory(self, name, expected_type):
        s = make_strategy(name)
        assert isinstance(s, expected_type)

    def test_unknown_strategy_raises(self):
        with pytest.raises(ValueError, match="Unknown spawn strategy"):
            make_strategy("does_not_exist")
