#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
# /// script
# requires-python = ">=3.11"
# dependencies = ["python-kacl==0.7.7"]
# ///
"""Tag and verify ubitofu releases.

    uv run ci/release.py tag [--remote origin]
    python3 ci/release.py check-tag TAG [--remote origin]
    uv run ci/release.py verify

tag runs on main when a person starts the cut release workflow. When the version
in pyproject.toml has no tag, it tags the commit that set that version and pushes
the tag, if that commit passed CI and a full run of the live tests. The GitHub
mirror's release workflow publishes it to PyPI and as a GitHub release.

check-tag runs there first using only the Python standard library. It refuses a
tag that `tag` did not make, or whose commit has not passed the mirror's own CI.
The live results cannot be read there, so for those it has only the tag's word.

verify checks CHANGELOG.md against .kacl.yml.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import tomllib
import urllib.parse
import urllib.request
from pathlib import Path

# Status contexts without their "(push)" or "(pull_request)" suffix.
REQUIRED_CHECKS = (
    "ci / go",
    "ci / gitleaks",
)
# Its dispatched runs post no commit status, so the runs themselves are read.
LIVE_WORKFLOW = "go-live.yml"

KACL = str(Path(sys.executable).parent / "kacl-cli")


def _full_run(run: dict, commit: str) -> bool:
    """Whether a live run tested all of the commit, with what it would ship with."""
    if run["trigger_event"] != "workflow_dispatch" or run["commit_sha"] != commit:
        return False
    inputs = json.loads(run["event_payload"]).get("inputs") or {}
    return inputs.get("line", "both") == "both" and not any(
        inputs.get(name) for name in ("run", "provider_ref", "sdk_ref")
    )


def missing(statuses: list[dict], runs: list[dict], commit: str) -> list[str]:
    """What the commit still needs. The newest result counts, and only success."""
    found = {}
    for status in sorted(statuses, key=lambda s: s["id"]):
        found[status["context"].rsplit(" (", 1)[0]] = status["status"]
    results = {check: found.get(check, "none") for check in REQUIRED_CHECKS}
    live = [run for run in runs if _full_run(run, commit)]
    newest = max(live, key=lambda run: run["id"], default={"status": "none"})
    results[f"full run of {LIVE_WORKFLOW}"] = newest["status"]
    return [f"{check}: {result}" for check, result in results.items() if result != "success"]


def _pages(path: str, key: str | None = None, **query: str) -> list[dict]:
    """Every page of a list in this repository's API, as the runner describes it."""
    base = f"{os.environ['GITHUB_API_URL']}/repos/{os.environ['GITHUB_REPOSITORY']}/{path}"
    items: list[dict] = []
    page = 1
    while True:
        params = urllib.parse.urlencode({**query, "limit": 50, "page": page})
        request = urllib.request.Request(
            f"{base}?{params}", headers={"Authorization": f"token {os.environ['GITHUB_TOKEN']}"}
        )
        with urllib.request.urlopen(request, timeout=60) as response:
            body = json.load(response)
        batch = body[key] if key else body
        if not batch:
            return items
        items += batch
        page += 1


def _run(*args: str) -> str:
    return subprocess.run(args, check=True, capture_output=True, text=True).stdout.strip()


def _version() -> str:
    return str(tomllib.loads(Path("pyproject.toml").read_text())["project"]["version"])


def _has_tag(tag: str) -> bool:
    return subprocess.run(["git", "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
                          capture_output=True).returncode == 0


def _release_commit() -> str:
    """The commit that set the current version: the release, tagged or not yet."""
    return _run("git", "log", "-1", "--format=%H", "-G", "^version = ", "HEAD", "--",
                "pyproject.toml")


def _tag(remote: str) -> str:
    tag = f"v{_version()}"
    _run("git", "fetch", "-q", "--tags", remote)
    if _has_tag(tag):
        return f"{tag} is already tagged; nothing to release"
    # The commit that set the version, not main's tip, which may carry
    # changes the release notes do not cover.
    commit = _release_commit()
    lacks = missing(
        _pages(f"statuses/{commit}"),
        _pages("actions/runs", "workflow_runs", head_sha=commit, workflow_id=LIVE_WORKFLOW),
        commit,
    )
    if lacks:
        raise SystemExit("\n  ".join([f"not tagging {tag}, {commit} lacks:", *lacks]))
    _run("git", "tag", "-a", tag, "-m", f"ubitofu {tag}", "-m", f"Checked-commit: {commit}", commit)
    _run("git", "push", "-q", remote, f"refs/tags/{tag}")
    return f"pushed {tag} on {commit[:12]}; the GitHub mirror's release workflow publishes it"


def _check_tag(remote: str, tag: str) -> str:
    ref = f"refs/tags/{tag}"
    # actions/checkout can replace the annotated tag with a plain one.
    _run("git", "fetch", "-q", "--force", remote, f"{ref}:{ref}")
    commit = _run("git", "rev-parse", f"{ref}^{{commit}}")
    header, _, message = _run("git", "cat-file", "-p", ref).partition("\n\n")
    if f"tag {tag}" not in header.splitlines():
        raise SystemExit(f"{tag} was not made by the cut release workflow")
    if f"Checked-commit: {commit}" not in message.splitlines():
        raise SystemExit(f"{tag} does not say that {commit} passed its checks")
    if _run("git", "rev-parse", "HEAD") != commit:
        raise SystemExit(f"the checkout is not {tag}")
    main = ["git", "merge-base", "--is-ancestor", commit, f"{remote}/main"]
    if subprocess.run(main, capture_output=True).returncode != 0:
        raise SystemExit(f"{tag} is not on main")
    if tag != f"v{_version()}":
        raise SystemExit(f"{tag} holds version {_version()}")
    # Anyone who can push a tag can write its message, but not these results. A pull
    # request's run is not proof: a fork's own workflow file can have made it.
    runs = _pages("actions/workflows/ci.yml/runs", "workflow_runs", head_sha=commit)
    ours = [run for run in runs if run["event"] in ("push", "workflow_dispatch")]
    newest = max(ours, key=lambda run: run["id"], default={"conclusion": "none"})
    if newest["conclusion"] != "success":
        raise SystemExit(f"{commit} has not passed ci here ({newest['conclusion']}); "
                         f"run ci on {tag} if it is missing, then run this again")
    return f"{tag} was cut from {commit[:12]} after its checks passed"


def _verify(_remote: str) -> str:
    return _run(KACL, "verify")


def main() -> int:
    parser = argparse.ArgumentParser(description="Cut a ubitofu release.")
    parser.add_argument("step", choices=["tag", "check-tag", "verify"])
    parser.add_argument("name", nargs="?", help="the tag, for check-tag")
    parser.add_argument("--remote", default="origin")
    arguments = parser.parse_args()
    if (arguments.step == "check-tag") != bool(arguments.name):
        parser.error("check-tag takes a tag, and nothing else does")
    if arguments.name:
        print(_check_tag(arguments.remote, arguments.name))
        return 0
    steps = {"tag": _tag, "verify": _verify}
    print(steps[arguments.step](arguments.remote))
    return 0


if __name__ == "__main__":
    sys.exit(main())
