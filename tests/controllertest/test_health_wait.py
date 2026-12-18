"""The console boot wait against a real container that stops before it is healthy."""

from __future__ import annotations

import time

import pytest

from .readiness import ReadinessError
from .support import _docker_available, exit_aware_health_wait

# A seed that gives up stops its console with exit 70. This stand-in does the
# same a few seconds in, behind a healthcheck that would otherwise keep it
# "starting" for the whole start period.
BUSYBOX = "busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"
NS = 1_000_000_000


@pytest.mark.controller
def test_the_boot_wait_fails_fast_when_the_container_stops():
    if not _docker_available():
        pytest.skip("docker unavailable")
    from testcontainers.core.container import DockerContainer

    container = (
        DockerContainer(BUSYBOX)
        .with_command(["sh", "-c", "sleep 3; exit 70"])
        .with_kwargs(healthcheck={
            "test": ["CMD", "false"],
            "interval": 1 * NS,
            "timeout": 1 * NS,
            "retries": 3,
            "start_period": 600 * NS,
        })
        .waiting_for(exit_aware_health_wait(600))
    )
    started = time.monotonic()
    try:
        with pytest.raises(ReadinessError, match="container exited with code 70"):
            container.start()
    finally:
        container.stop()
    assert time.monotonic() - started < 120, "the wait sat out the start period"
