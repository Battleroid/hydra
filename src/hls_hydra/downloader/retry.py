"""Retry logic using tenacity."""
from tenacity import (
    retry,
    retry_if_exception_type,
    stop_after_attempt,
    wait_exponential,
    before_sleep_log,
)
import httpx
import asyncio
import logging

logger = logging.getLogger(__name__)


def make_download_retry(max_attempts: int = 5):
    """Create a retry decorator for segment downloads."""
    return retry(
        stop=stop_after_attempt(max_attempts),
        wait=wait_exponential(multiplier=1, min=2, max=30),
        retry=retry_if_exception_type((httpx.HTTPError, asyncio.TimeoutError, httpx.TimeoutException)),
        before_sleep=before_sleep_log(logger, logging.WARNING),
        reraise=True,
    )
