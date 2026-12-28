# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Unit tests for the herder process driver (unmarked — no docker needed).

Every case runs a real child process over real pipes: the deadlock, the
signal handling and the "no terminal event" path only exist there, and a
mocked stream would prove none of them.
"""
import subprocess
import sys
from pathlib import Path

import pytest

from . import pins
from .herder import (
    SYNTHETIC_IMAGE_ENV,
    Herder,
    HerderError,
    child_env,
    herder_argv,
    synthetic_image_for,
)

FAKE = str(Path(__file__).parent / "testdata" / "fake_herder.py")
PINNED = pins.EMU_VERSION
REQUEST = {"version": 1, "devices": [{"model": "USM8P"}]}


def fake(mode: str) -> list[str]:
    return [sys.executable, FAKE, mode]


@pytest.fixture
def herder():
    """Builds Herders and guarantees each is torn down, however it ended."""
    made = []

    def factory(mode: str, request: dict | None = None) -> Herder:
        h = Herder(fake(mode), request if request is not None else REQUEST)
        made.append(h)
        h.start()
        return h

    yield factory
    for h in made:
        h.kill()


# --- the argv builder -------------------------------------------------

def test_argv_reads_the_request_from_stdin():
    argv = herder_argv("/bin/herder", network="netA", inform_url="http://172.28.0.2:8080/inform")
    assert argv[0] == "/bin/herder"
    assert "--devices" in argv
    assert argv[argv.index("--devices") + 1] == "-"


def test_argv_carries_the_network_and_inform_url():
    argv = herder_argv("/bin/herder", network="netA", inform_url="http://172.28.0.2:8080/inform")
    assert argv[argv.index("--network") + 1] == "netA"
    assert argv[argv.index("--inform-url") + 1] == "http://172.28.0.2:8080/inform"


def test_argv_omits_synthetic_image_when_unset():
    # A release build has a version-matched default; passing an empty
    # override would break it, so the flag must be absent, not empty.
    argv = herder_argv("/bin/herder", network="n", inform_url="http://172.28.0.2:8080/inform")
    assert "--synthetic-image" not in argv


def test_argv_passes_a_selected_synthetic_image():
    argv = herder_argv("/bin/herder", network="n", inform_url="http://172.28.0.2:8080/inform",
                       synthetic_image="unifi-emu:dev")
    assert argv[argv.index("--synthetic-image") + 1] == "unifi-emu:dev"


# --- choosing the synthetic image for a given binary ------------------
#
# A release herder compiles in the image built from its own tag, so the
# right thing to pass is nothing at all. Only a development build, which
# has no default, needs one supplied.

def test_a_pinned_release_binary_needs_no_image_override():
    assert synthetic_image_for(PINNED, "") == ""


def test_an_explicit_override_wins_over_the_compiled_default():
    assert synthetic_image_for(PINNED, "unifi-emu:local") == "unifi-emu:local"


def test_a_development_build_requires_an_override():
    # No compiled default: without one the herder fails validate with
    # synthetic_image_required, so say so here instead. This goes through
    # the skip-vs-fail knob, and pytest outcomes derive from BaseException
    # rather than Exception — catching Exception would let the skip escape
    # and silently pass this test by not running it.
    with pytest.raises(BaseException, match=SYNTHETIC_IMAGE_ENV) as exc:
        synthetic_image_for("dev", "")
    assert exc.typename == "Skipped"


def test_a_development_build_hard_fails_where_a_skip_is_not_allowed(monkeypatch):
    # Same condition under UNIFI_TEST_REQUIRE, which CI always sets: no
    # skip may satisfy a required check.
    monkeypatch.setenv("UNIFI_TEST_REQUIRE", "1")
    with pytest.raises(BaseException, match=SYNTHETIC_IMAGE_ENV) as exc:
        synthetic_image_for("dev", "")
    assert exc.typename == "Failed"


def test_a_development_build_is_fine_with_an_override():
    assert synthetic_image_for("dev", "unifi-emu:local") == "unifi-emu:local"


def test_a_binary_off_the_pin_is_refused():
    # Drift: this suite would silently be testing a different emulator
    # than the one pins.py declares.
    with pytest.raises(HerderError, match=PINNED):
        synthetic_image_for("0.4.2", "")


def test_an_override_does_not_excuse_a_drifted_binary():
    # The image is only half of it — the protocol and the flags come from
    # the binary, so a stale one is drift no matter which image it starts.
    with pytest.raises(HerderError, match=PINNED):
        synthetic_image_for("0.4.2", "unifi-emu:local")


# --- the ready path ---------------------------------------------------

def test_ready_returns_the_resolved_identities(herder):
    devices = herder("ready").wait_ready(timeout_s=30)
    assert len(devices) == 1
    assert devices[0].model == "USM8P"
    assert devices[0].mac == "02:00:00:00:00:00"
    assert devices[0].ip == "172.28.0.4"


def test_ready_ignores_unknown_fields(herder):
    # The protocol may grow fields within version 1; an unknown one is not
    # an error and must not reach the caller as a surprise attribute.
    devices = herder("ready").wait_ready(timeout_s=30)
    assert not hasattr(devices[0], "runtime_hint")


def test_the_request_reaches_the_child_on_stdin(herder):
    request = {"version": 1, "devices": [{"model": "U7PRO"}, {"model": "UGW3"}]}
    devices = herder("ready", request).wait_ready(timeout_s=30)
    assert [d.model for d in devices] == ["U7PRO", "UGW3"]


def test_a_flooded_stderr_does_not_deadlock_ready(herder):
    # The child writes far more than a pipe buffer holds before `ready`. A
    # driver that reads stderr only at teardown never gets here.
    devices = herder("noisy").wait_ready(timeout_s=60)
    assert len(devices) == 1


def test_device_logs_are_kept_as_failure_evidence(herder):
    h = herder("noisy")
    h.wait_ready(timeout_s=60)
    # `ready` arrives on stdout; the stderr drain is a separate thread and
    # may still be behind the pipe on a loaded host. Evidence is read after
    # the run stops, which joins the drains, so assert from there.
    h.stop(timeout_s=30)
    assert "device log line 7999" in h.stderr_text


# --- teardown ---------------------------------------------------------

def test_stop_requires_the_terminal_stopped_event(herder):
    h = herder("ready")
    h.wait_ready(timeout_s=30)
    h.stop(timeout_s=30)
    assert h.returncode == 0


def test_stop_kills_a_herder_that_ignores_the_signal(herder):
    h = herder("deaf")
    h.wait_ready(timeout_s=30)
    with pytest.raises(HerderError, match="did not stop"):
        h.stop(timeout_s=1)
    assert h.returncode is not None  # killed, not left running


# --- failure paths ----------------------------------------------------

def test_a_failed_event_names_its_code_and_phase(herder):
    with pytest.raises(HerderError) as exc:
        herder("failed-early").wait_ready(timeout_s=30)
    assert "network_not_found" in str(exc.value)
    assert "validate" in str(exc.value)


def test_an_exit_without_a_terminal_event_surfaces_stderr(herder):
    # The 2026-08-01 herder bug: `started`, then a panic and exit 2 with no
    # terminal event. Silence here would read as a hung fixture.
    with pytest.raises(HerderError) as exc:
        herder("crash").wait_ready(timeout_s=30)
    message = str(exc.value)
    assert "exit 2" in message
    assert "panic" in message


def test_a_newer_protocol_version_is_ignored_not_interpreted(herder):
    # Fields may be added within protocol 1, so unknown fields are ignored.
    # A new version is a different contract this driver must not read as if
    # it were this one — but skipping it silently would surface as an
    # unexplained timeout, so the wait says what it skipped.
    with pytest.raises(HerderError, match="protocol 2"):
        herder("protocol2").wait_ready(timeout_s=1.0)


def test_non_protocol_output_on_stdout_is_still_an_error(herder):
    # stdout carries the protocol and nothing else, so a line that is not
    # even an event is a broken contract rather than a future one.
    with pytest.raises(HerderError, match="non-protocol"):
        herder("chatty").wait_ready(timeout_s=30)


def test_a_failure_after_ready_is_reported_at_stop(herder):
    h = herder("die-after-ready")
    h.wait_ready(timeout_s=30)
    with pytest.raises(HerderError):
        h.stop(timeout_s=10)


def test_a_binary_that_never_says_started_fails_on_the_short_clock(herder):
    # `started` precedes even request decoding, so its absence means this is
    # not the herder — the likeliest shape of a mistyped binary path. That
    # must not cost the whole startup budget in silence.
    h = herder("mute")
    with pytest.raises(HerderError, match="started"):
        h.wait_started(timeout_s=0.5)


def test_waiting_past_the_deadline_fails_loudly(herder):
    h = herder("silent")
    with pytest.raises(HerderError, match="ready"):
        h.wait_ready(timeout_s=0.5)


# --- schema checks -----------------------------------------------------

def test_a_request_with_an_unknown_field_is_refused_before_the_herder_starts():
    # The herder rejects unknown request fields, so this would fail anyway.
    # Refusing it here names the field and never spawns the child.
    h = Herder(fake("ready"), {"version": 1, "devices": [{"model": "USM8P", "colour": "red"}]})
    with pytest.raises(HerderError) as exc:
        h.start()
    message = str(exc.value)
    assert "request.schema.json" in message
    assert "$.devices[0]" in message
    assert "colour" in message
    assert h.returncode is None


@pytest.mark.parametrize(
    ("request_doc", "detail"),
    [
        ({"version": 2, "devices": [{"model": "USM8P"}]}, "$.version"),
        ({"version": 1, "devices": []}, "$.devices"),
        ({"version": 1, "devices": [{"mac": "02:00:00:00:00:01"}]}, "'model' is a required"),
        ({"version": 1, "devices": [{"model": "USM8P", "state": {}}]}, "'mac' is a dependency"),
    ],
)
def test_a_malformed_request_is_refused_with_its_path(request_doc, detail):
    with pytest.raises(HerderError) as exc:
        Herder(fake("ready"), request_doc).start()
    assert detail in str(exc.value)


def test_a_request_carrying_saved_state_is_accepted(herder):
    # 0.6.1 takes a device's saved session state back in. It needs the mac
    # the state was saved under.
    request = {"version": 1, "devices": [
        {"model": "USM8P", "mac": "02:00:00:00:00:09", "state": {"adopted": True}},
    ]}
    devices = herder("ready", request).wait_ready(timeout_s=30)
    assert devices[0].mac == "02:00:00:00:00:09"


def test_an_unknown_failure_code_is_still_a_failure(herder):
    # Protocol 1 may add codes, so the schema accepts one it does not know.
    # Accepting the event must not mean accepting the run.
    with pytest.raises(HerderError) as exc:
        herder("failed-unknown-code").wait_ready(timeout_s=30)
    assert "brand_new_failure" in str(exc.value)
    assert "does not match" not in str(exc.value)


def test_a_child_that_exits_before_reading_the_request_is_reported(herder, monkeypatch):
    popen = subprocess.Popen

    def exited(*args, **kwargs):
        proc = popen(*args, **kwargs)
        proc.wait(timeout=30)
        return proc

    monkeypatch.setattr(subprocess, "Popen", exited)
    with pytest.raises(HerderError, match="network_not_found"):
        herder("failed-early").wait_ready(timeout_s=30)


def test_a_known_code_in_the_wrong_phase_breaks_the_schema(herder):
    with pytest.raises(HerderError) as exc:
        herder("failed-wrong-phase").wait_ready(timeout_s=30)
    message = str(exc.value)
    assert "does not match its schema" in message
    assert "$.phase" in message


@pytest.mark.parametrize(
    ("mode", "detail"),
    [("ready-bad-mac", "$.devices[0].mac"), ("ready-no-ip", "'ip' is a required property")],
)
def test_a_ready_event_that_breaks_its_schema_fails_the_run(herder, mode, detail):
    with pytest.raises(HerderError) as exc:
        herder(mode).wait_ready(timeout_s=30)
    message = str(exc.value)
    assert "does not match its schema" in message
    assert detail in message


# --- the environment handed to the child --------------------------------

def test_an_existing_docker_host_is_passed_through(monkeypatch):
    monkeypatch.setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
    assert child_env()["DOCKER_HOST"] == "unix:///var/run/docker.sock"


def test_no_docker_host_is_invented_when_ours_is_unset(monkeypatch):
    # The Docker SDK normalises a unix socket to "http+docker://localhost",
    # which is a transport URL, not a host string. Passing that on makes the
    # herder fail validate with docker_unavailable — and it is worse than
    # useless, because the child resolves the daemon from more sources than
    # we do. Whatever reached the daemon for us reaches it for the child.
    monkeypatch.delenv("DOCKER_HOST", raising=False)
    assert "DOCKER_HOST" not in child_env()


def test_the_reaper_is_never_disabled_for_the_child(monkeypatch):
    # The herder refuses to run with the reaper off, because crash cleanup is
    # the only thing that removes device containers when it is killed.
    monkeypatch.setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
    assert "TESTCONTAINERS_RYUK_DISABLED" not in child_env()
