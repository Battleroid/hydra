"""Async proxy health check worker."""
from __future__ import annotations
import asyncio
import logging
import math
import uuid

import httpx

logger = logging.getLogger(__name__)

CHECK_URL = "http://www.google.com/generate_204"
CHECK_TIMEOUT = 10


def compute_health_score(successes: int, failures: int) -> float:
    """
    Wilson score lower bound — gives a conservative estimate
    that accounts for small sample sizes.
    Falls back to simple ratio for large samples.
    """
    n = successes + failures
    if n == 0:
        return 1.0  # new proxy: assume healthy
    if n < 10:
        # Simple ratio for small samples
        return successes / n
    # Wilson score lower bound (95% confidence)
    z = 1.96
    phat = successes / n
    lower = (phat + z*z/(2*n) - z * math.sqrt((phat*(1-phat) + z*z/(4*n))/n)) / (1 + z*z/n)
    return max(0.0, min(1.0, lower))


async def check_proxy(proxy_url: str, timeout: int = CHECK_TIMEOUT) -> bool:
    """Return True if proxy responds successfully."""
    try:
        async with httpx.AsyncClient(
            proxies={"http://": proxy_url, "https://": proxy_url},
            timeout=timeout,
        ) as client:
            resp = await client.get(CHECK_URL)
            return resp.status_code in (200, 204)
    except Exception as exc:
        logger.debug("Proxy %s health check failed: %s", proxy_url, exc)
        return False
