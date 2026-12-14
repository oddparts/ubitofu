# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""The provider mirror that keeps scenario inits off the registry."""

from __future__ import annotations

import subprocess

import pytest

from . import sandbox
from .pins import PROVIDER_SOURCE, PROVIDER_UPGRADE_FROM_VERSION, PROVIDER_VERSION


def _tofu(outcomes: list[int], calls: list[str]):
    def run(args, cwd, capture_output, text):
        calls.append(f"{' '.join(args[:3])} {cwd.rsplit('/', 1)[-1]}")
        return subprocess.CompletedProcess(args, outcomes.pop(0), "", "registry timeout")
    return run


def test_each_release_is_mirrored_once_and_a_timeout_is_retried(tmp_path, monkeypatch):
    """Catches a mirror that misses the upgrade scenario's release or gives up on one timeout."""
    calls: list[str] = []
    monkeypatch.delenv("UNIFI_TEST_PROVIDER_VERSION", raising=False)
    monkeypatch.setattr(sandbox.subprocess, "run", _tofu([1, 0, 0], calls))
    monkeypatch.setattr(sandbox.time, "sleep", lambda seconds: None)

    config = sandbox.mirror_provider(tmp_path)

    first, second = sorted([PROVIDER_UPGRADE_FROM_VERSION, PROVIDER_VERSION])
    assert calls == [f"tofu providers mirror seed-{first}", f"tofu providers mirror seed-{first}",
                     f"tofu providers mirror seed-{second}"]
    text = config.read_text()
    assert f'path    = "{tmp_path / "mirror"}"' in text
    assert text.count(f'"{PROVIDER_SOURCE}"') == 2


def test_a_mirror_that_keeps_failing_says_which_release(tmp_path, monkeypatch):
    monkeypatch.setattr(sandbox.subprocess, "run", _tofu([1, 1], []))
    monkeypatch.setattr(sandbox.time, "sleep", lambda seconds: None)

    with pytest.raises(RuntimeError, match="exited 1 2 times"):
        sandbox.mirror_provider(tmp_path, attempts=2)
