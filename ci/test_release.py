# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""The release tool tags only commits that passed CI and a full live run."""

from __future__ import annotations

import importlib.util
import json
import subprocess
from pathlib import Path

import pytest

REPOSITORY = Path(__file__).resolve().parents[1]


def _load(name: str):
    spec = importlib.util.spec_from_file_location(name, REPOSITORY / "ci" / f"{name}.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


release = _load("release")
missing = release.missing

COMMIT = "a" * 40
PASSED = [
    {"id": i, "status": "success", "context": f"{check} (pull_request)"}
    for i, check in enumerate(release.REQUIRED_CHECKS)
]


def _live(run_id: int = 1, status: str = "success", commit: str = COMMIT, **inputs: str) -> dict:
    return {
        "id": run_id,
        "status": status,
        "commit_sha": commit,
        "trigger_event": "workflow_dispatch",
        "event_payload": json.dumps({"inputs": inputs}),
    }


def test_a_commit_that_passed_everything_lacks_nothing() -> None:
    assert missing(PASSED, [_live(line="both", run="")], COMMIT) == []


@pytest.mark.parametrize("result", ["failure", "pending", "skipped"])
def test_the_newest_result_of_a_check_counts(result: str) -> None:
    newer = {"id": 99, "status": result, "context": "ci / go (push)"}

    assert missing([newer, *PASSED], [_live()], COMMIT) == [f"ci / go: {result}"]


@pytest.mark.parametrize(
    ("runs", "result"),
    [
        ([], "none"),
        ([_live(line="11")], "none"),
        ([_live(run="TestTypes")], "none"),
        ([_live(provider_ref="main")], "none"),
        ([_live(commit="b" * 40)], "none"),
        ([{**_live(), "trigger_event": "schedule"}], "none"),
        ([_live(2, "running"), _live(1)], "running"),
    ],
)
def test_only_a_full_live_run_of_the_commit_counts(runs: list[dict], result: str) -> None:
    assert missing(PASSED, runs, COMMIT) == [f"full run of go-live.yml: {result}"]


def _git(*args: str) -> str:
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout.strip()


@pytest.fixture
def commit(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> str:
    """A clone, with its one commit pushed to main, as the working directory."""
    for who in ("AUTHOR", "COMMITTER"):
        monkeypatch.setenv(f"GIT_{who}_NAME", "test")
        monkeypatch.setenv(f"GIT_{who}_EMAIL", "test@example.invalid")
    monkeypatch.setenv("GIT_CONFIG_GLOBAL", "/dev/null")
    _git("init", "-q", "--bare", "-b", "main", str(tmp_path / "origin"))
    _git("clone", "-q", str(tmp_path / "origin"), str(tmp_path / "clone"))
    monkeypatch.chdir(tmp_path / "clone")
    Path("pyproject.toml").write_text('[project]\nversion = "0.12.0"\n')
    _git("add", ".")
    _git("commit", "-q", "-m", "one")
    _git("push", "-q", "origin", "HEAD:main")
    return _git("rev-parse", "HEAD")


def test_tag_pushes_only_a_checked_commit(commit: str, monkeypatch: pytest.MonkeyPatch) -> None:
    lists = {f"statuses/{commit}": PASSED, "actions/runs": []}
    monkeypatch.setattr(release, "_pages", lambda path, *_, **__: lists[path])
    with pytest.raises(SystemExit, match=r"not tagging v0\.12\.0"):
        release._tag("origin")
    assert _git("ls-remote", "--tags", "origin") == ""

    lists["actions/runs"] = [_live(commit=commit)]
    lists["actions/workflows/ci.yml/runs"] = [_mirror()]
    release._tag("origin")
    assert "refs/tags/v0.12.0" in _git("ls-remote", "--tags", "origin")
    assert "after its checks passed" in release._check_tag("origin", "v0.12.0")


def _mirror(run_id: int = 1, conclusion: str | None = "success", event: str = "push") -> dict:
    return {"id": run_id, "conclusion": conclusion, "event": event}


@pytest.mark.parametrize(
    ("runs", "passes"),
    [
        ([], False),
        ([_mirror(conclusion="failure")], False),
        ([_mirror(conclusion=None)], False),
        ([_mirror(event="pull_request")], False),
        ([_mirror(2, "failure"), _mirror(1)], False),
        ([_mirror(1, "failure"), _mirror(2, event="workflow_dispatch")], True),
    ],
)
def test_check_tag_needs_more_than_the_tags_word(
    commit: str, monkeypatch: pytest.MonkeyPatch, runs: list[dict], passes: bool
) -> None:
    asked = []
    monkeypatch.setattr(release, "_pages", lambda *a, **query: asked.append(query) or runs)
    _git("tag", "-a", "v0.12.0", "-m", f"Checked-commit: {commit}")
    _git("push", "-q", "--tags", "origin")
    if passes:
        release._check_tag("origin", "v0.12.0")
    else:
        with pytest.raises(SystemExit, match="has not passed ci here"):
            release._check_tag("origin", "v0.12.0")
    assert asked == [{"head_sha": commit}]


def test_check_tag_refuses_what_tag_did_not_make(commit: str) -> None:
    checked = f"Checked-commit: {commit}"
    _git("tag", "v0.0.1")
    _git("tag", "-a", "v0.0.2", "-m", "by hand")
    _git("tag", "-a", "v0.0.3", "-m", checked)
    _git("update-ref", "refs/tags/v0.0.4", "refs/tags/v0.0.3")
    _git("commit", "-q", "--allow-empty", "-m", "off main")
    off_main = f"Checked-commit: {_git('rev-parse', 'HEAD')}"
    _git("tag", "-a", "v0.0.5", "-m", off_main)
    _git("push", "-q", "--tags", "origin")

    for tag, why in {
        "v0.0.1": "not made by",
        "v0.0.2": "does not say",
        "v0.0.4": "not made by",
        "v0.0.3": "the checkout is not",
        "v0.0.5": "not on main",
    }.items():
        with pytest.raises(SystemExit, match=why):
            release._check_tag("origin", tag)
    _git("checkout", "-q", "v0.0.3")
    with pytest.raises(SystemExit, match="holds version"):
        release._check_tag("origin", "v0.0.3")
