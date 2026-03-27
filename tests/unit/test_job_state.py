"""Tests for job and segment state machine transitions."""
import pytest

from hls_hydra.db.models import JobStatus, SegmentState
from hls_hydra.job.state import (
    InvalidStateTransitionError,
    validate_job_transition,
    validate_segment_transition,
)


class TestValidJobTransitions:
    """Test all valid job status transitions."""

    def test_pending_to_running(self):
        validate_job_transition(JobStatus.PENDING, JobStatus.RUNNING)

    def test_pending_to_failed(self):
        validate_job_transition(JobStatus.PENDING, JobStatus.FAILED)

    def test_running_to_done(self):
        validate_job_transition(JobStatus.RUNNING, JobStatus.DONE)

    def test_running_to_paused(self):
        validate_job_transition(JobStatus.RUNNING, JobStatus.PAUSED)

    def test_running_to_failed(self):
        validate_job_transition(JobStatus.RUNNING, JobStatus.FAILED)

    def test_paused_to_running(self):
        validate_job_transition(JobStatus.PAUSED, JobStatus.RUNNING)

    def test_paused_to_failed(self):
        validate_job_transition(JobStatus.PAUSED, JobStatus.FAILED)

    def test_failed_to_pending(self):
        """Allow retry from failed state."""
        validate_job_transition(JobStatus.FAILED, JobStatus.PENDING)

    def test_accepts_string_values(self):
        """Transition validator also accepts raw string values."""
        validate_job_transition("pending", "running")
        validate_job_transition("running", "done")


class TestInvalidJobTransitions:
    """Test that invalid job transitions raise errors."""

    def test_done_to_running_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.DONE, JobStatus.RUNNING)

    def test_done_to_pending_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.DONE, JobStatus.PENDING)

    def test_done_to_failed_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.DONE, JobStatus.FAILED)

    def test_done_to_paused_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.DONE, JobStatus.PAUSED)

    def test_pending_to_done_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.PENDING, JobStatus.DONE)

    def test_pending_to_paused_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.PENDING, JobStatus.PAUSED)

    def test_failed_to_running_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.FAILED, JobStatus.RUNNING)

    def test_failed_to_done_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_job_transition(JobStatus.FAILED, JobStatus.DONE)


class TestValidSegmentTransitions:
    """Test all valid segment state transitions."""

    def test_pending_to_downloading(self):
        validate_segment_transition(SegmentState.PENDING, SegmentState.DOWNLOADING)

    def test_pending_to_skipped(self):
        validate_segment_transition(SegmentState.PENDING, SegmentState.SKIPPED)

    def test_downloading_to_done(self):
        validate_segment_transition(SegmentState.DOWNLOADING, SegmentState.DONE)

    def test_downloading_to_failed(self):
        validate_segment_transition(SegmentState.DOWNLOADING, SegmentState.FAILED)

    def test_downloading_to_pending_resume(self):
        """Downloading back to pending allows resume/retry."""
        validate_segment_transition(SegmentState.DOWNLOADING, SegmentState.PENDING)

    def test_failed_to_pending_retry(self):
        """Failed segments can be retried by going back to pending."""
        validate_segment_transition(SegmentState.FAILED, SegmentState.PENDING)

    def test_accepts_string_values(self):
        """Transition validator also accepts raw string values."""
        validate_segment_transition("pending", "downloading")
        validate_segment_transition("downloading", "done")


class TestInvalidSegmentTransitions:
    """Test that invalid segment transitions raise errors."""

    def test_done_to_pending_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.DONE, SegmentState.PENDING)

    def test_done_to_failed_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.DONE, SegmentState.FAILED)

    def test_done_to_downloading_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.DONE, SegmentState.DOWNLOADING)

    def test_skipped_to_pending_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.SKIPPED, SegmentState.PENDING)

    def test_skipped_to_done_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.SKIPPED, SegmentState.DONE)

    def test_pending_to_done_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.PENDING, SegmentState.DONE)

    def test_pending_to_failed_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.PENDING, SegmentState.FAILED)

    def test_failed_to_done_raises(self):
        with pytest.raises(InvalidStateTransitionError):
            validate_segment_transition(SegmentState.FAILED, SegmentState.DONE)
