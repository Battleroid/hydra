"""Job and segment state machines with transition validation."""
from __future__ import annotations

from hls_hydra.db.models import JobStatus, SegmentState

VALID_JOB_TRANSITIONS: dict[str, set[str]] = {
    JobStatus.PENDING: {JobStatus.RUNNING, JobStatus.FAILED},
    JobStatus.RUNNING: {JobStatus.PAUSED, JobStatus.DONE, JobStatus.FAILED},
    JobStatus.PAUSED: {JobStatus.RUNNING, JobStatus.FAILED},
    JobStatus.DONE: set(),
    JobStatus.FAILED: {JobStatus.PENDING},  # allow retry
}

VALID_SEGMENT_TRANSITIONS: dict[str, set[str]] = {
    SegmentState.PENDING: {SegmentState.DOWNLOADING, SegmentState.SKIPPED},
    SegmentState.DOWNLOADING: {SegmentState.DONE, SegmentState.FAILED, SegmentState.PENDING},
    SegmentState.DONE: set(),
    SegmentState.FAILED: {SegmentState.PENDING},  # allow retry
    SegmentState.SKIPPED: set(),
}


class InvalidStateTransitionError(Exception):
    pass


def validate_job_transition(from_status: str, to_status: str) -> None:
    """Validate that a job status transition is allowed.

    Raises InvalidStateTransitionError if the transition is not permitted.
    """
    # Normalize to enum instances for dict lookup
    try:
        from_key = JobStatus(from_status)
    except ValueError:
        raise InvalidStateTransitionError(f"Unknown job status: {from_status}")
    try:
        to_key = JobStatus(to_status)
    except ValueError:
        raise InvalidStateTransitionError(f"Unknown job status: {to_status}")

    allowed = VALID_JOB_TRANSITIONS.get(from_key, set())
    if to_key not in allowed:
        raise InvalidStateTransitionError(
            f"Invalid job transition: {from_status} -> {to_status}"
        )


def validate_segment_transition(from_state: str, to_state: str) -> None:
    """Validate that a segment state transition is allowed.

    Raises InvalidStateTransitionError if the transition is not permitted.
    """
    try:
        from_key = SegmentState(from_state)
    except ValueError:
        raise InvalidStateTransitionError(f"Unknown segment state: {from_state}")
    try:
        to_key = SegmentState(to_state)
    except ValueError:
        raise InvalidStateTransitionError(f"Unknown segment state: {to_state}")

    allowed = VALID_SEGMENT_TRANSITIONS.get(from_key, set())
    if to_key not in allowed:
        raise InvalidStateTransitionError(
            f"Invalid segment transition: {from_state} -> {to_state}"
        )
