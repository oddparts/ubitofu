# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Go binaries are released from v1.0.0, stamped with the tag."""

from __future__ import annotations

import hashlib
from pathlib import Path

import pytest
import yaml
from ci import go_release

RELEASE = Path(__file__).resolve().parents[1] / ".github" / "workflows" / "release.yml"


@pytest.mark.parametrize("tag", ["v0.11.5", "v0.99.0", "1.0.0", "v1.0.0-rc1", "main"])
def test_no_binaries_for_python_or_malformed_tags(tag, tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(go_release.subprocess, "run", lambda *a, **k: pytest.fail("built"))

    with pytest.raises(SystemExit):
        go_release.build(tag, tmp_path / "dist")

    assert not (tmp_path / "dist").exists()


def test_each_target_is_static_stamped_and_summed(tmp_path, monkeypatch) -> None:
    built = []

    def compile_(args, *, env, **_kwargs) -> None:
        assert "-trimpath" in args
        assert "-X main.version=v1.0.0" in args[args.index("-ldflags") + 1]
        assert env["CGO_ENABLED"] == "0"
        built.append((env["GOOS"], env["GOARCH"]))
        Path(args[args.index("-o") + 1]).write_text(env["GOOS"] + env["GOARCH"])

    monkeypatch.setattr(go_release.subprocess, "run", compile_)

    go_release.build("v1.0.0", tmp_path)

    assert built == [
        ("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64")
    ]
    assert (tmp_path / "SHA256SUMS").read_text().splitlines() == [
        f"{hashlib.sha256((os_ + arch).encode()).hexdigest()}  ubitofu_1.0.0_{os_}_{arch}"
        for os_, arch in built
    ]


def test_the_binaries_job_skips_python_tags_and_holds_nothing_up() -> None:
    jobs = yaml.safe_load(RELEASE.read_text())["jobs"]

    assert "!startsWith(github.ref, 'refs/tags/v0.')" in jobs["go-binaries"]["if"]
    assert jobs["go-binaries"]["needs"] == "github-release"
    assert all("go-binaries" not in str(job.get("needs", "")) for job in jobs.values())
