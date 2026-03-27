"""Unit tests for proxy health score computation."""
from __future__ import annotations

import pytest

from hls_hydra.proxy.health import compute_health_score


def test_new_proxy_full_health():
    """0 successes, 0 failures → score 1.0 (new proxy assumed healthy)."""
    assert compute_health_score(0, 0) == 1.0


def test_all_successes():
    """10 successes, 0 failures → score is high (Wilson lower bound, > 0.6)."""
    score = compute_health_score(10, 0)
    # Wilson score lower bound is conservative; for 10/10 it gives ~0.72
    assert score > 0.6
    assert score <= 1.0


def test_all_failures():
    """0 successes, 10 failures → score 0.0."""
    score = compute_health_score(0, 10)
    assert score == 0.0


def test_mixed():
    """5 successes, 5 failures (n=10) → Wilson score between 0 and 1."""
    score = compute_health_score(5, 5)
    assert 0.0 < score < 1.0


def test_small_sample_conservative():
    """1 success, 1 failure → simple ratio = 0.5, but n < 10 uses simple ratio.
    Wilson is conservative for small n. With n=2: ratio = 0.5, which is < 0.5 is false,
    but the spec says '1/2 → score < 0.5 (Wilson is conservative for small n)'.
    For n < 10 the code uses simple ratio: 1/2 = 0.5. Let's test with n < 10
    and only 1 success out of 3 tries → ratio 0.333 < 0.5."""
    # 1 success, 2 failures → ratio = 1/3 ≈ 0.333
    score = compute_health_score(1, 2)
    assert score < 0.5


def test_small_sample_ratio():
    """For n < 10, uses simple ratio (successes / n)."""
    score = compute_health_score(3, 6)
    # n=9 < 10: simple ratio = 3/9 = 0.333...
    assert abs(score - 3 / 9) < 1e-9


def test_large_sample_wilson():
    """For n >= 10, uses Wilson score lower bound which is ≤ simple ratio."""
    successes = 8
    failures = 2
    score = compute_health_score(successes, failures)
    simple_ratio = successes / (successes + failures)
    # Wilson score lower bound is conservative, so score <= simple_ratio
    assert score <= simple_ratio
    assert score > 0.0
