#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
# /// script
# requires-python = ">=3.11"
# dependencies = ["packaging", "python-kacl==0.7.7"]
# ///
"""Release ubitofu when a merge changes what an install pulls in.

    uv run ci/release.py stage
    uv run ci/release.py tag [--remote origin]
    uv run ci/release.py check-tag TAG
    uv run ci/release.py verify

stage runs on a pull request's branch. Renovate runs it as a post-upgrade
task, so a dependency or requires-python update carries its own release. It
compares the runtime dependencies and requires-python with the commit that
set the current version. When they differ it adds a CHANGELOG entry per change,
releases Unreleased with python-kacl and bumps the version with uv: minor when
Unreleased lists breaking changes, else patch. Otherwise it changes nothing.
The release then reaches main through the pull request's checks, the denylist
check among them.

tag runs on main when a person starts the cut release workflow. When the version
in pyproject.toml has no tag, it tags the commit that set that version and pushes
the tag, if that commit passed CI and a full run of the live tests. The GitHub
mirror's release workflow publishes it to PyPI and as a GitHub release.

check-tag runs there first. It refuses a tag that `tag` did not make, or whose
commit has not passed the mirror's own CI. The live results cannot be read there,
so for those it has only the tag's word.

verify checks CHANGELOG.md against .kacl.yml, so stage can rely on it.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tomllib
import urllib.parse
import urllib.request
from pathlib import Path

from packaging.requirements import Requirement
from packaging.specifiers import SpecifierSet

# Status contexts without their "(push)" or "(pull_request)" suffix.
REQUIRED_CHECKS = (
    "ci / pythons",
    "ci / go",
    "ci / gitleaks",
    "ci / forge-test / Python 3.11 (3.11)",
    "ci / forge-test / Python 3.15 (3.15)",
)
# Its dispatched runs post no commit status, so the runs themselves are read.
LIVE_WORKFLOW = "go-live.yml"

KACL = str(Path(sys.executable).parent / "kacl-cli")


def runtime(pyproject: str) -> tuple[str, dict[str, str]]:
    """requires-python and each runtime dependency's specifier."""
    project = tomllib.loads(pyproject)["project"]
    deps = {}
    for line in project.get("dependencies", []):
        requirement = Requirement(line)
        deps[requirement.name] = str(requirement.specifier)
    return project["requires-python"], deps


def minors(requires_python: str) -> list[str]:
    spec = SpecifierSet(requires_python)
    return [f"3.{minor}" for minor in range(30) if f"3.{minor}" in spec]


def _pin(spec: str) -> str:
    return spec[2:] if re.fullmatch(r"==[^,]+", spec) else f"`{spec}`"


def changelog_entries(old: str, new: str) -> list[str]:
    """One CHANGELOG entry per runtime change between two pyproject files."""
    old_python, old_deps = runtime(old)
    new_python, new_deps = runtime(new)
    entries = []
    old_minors, new_minors = minors(old_python), minors(new_python)
    added = [v for v in new_minors if v not in old_minors]
    dropped = [v for v in old_minors if v not in new_minors]
    if added:
        entries.append(f"ubitofu installs on Python {', '.join(added)}.")
    if dropped:
        entries.append(f"ubitofu no longer installs on Python {', '.join(dropped)}.")
    for name in sorted(old_deps.keys() | new_deps.keys()):
        before, after = old_deps.get(name), new_deps.get(name)
        if before == after:
            continue
        if before is None:
            entries.append(f"Requires {name} {_pin(after or '')}.")
        elif after is None:
            entries.append(f"No longer requires {name}.")
        else:
            entries.append(f"Requires {name} {_pin(after)}, up from {_pin(before)}.")
    return entries


def unreleased(changelog: str) -> str:
    """The body of the Unreleased section."""
    section = r"^## \[Unreleased\]\n(.*?)(?=^## \[|\Z)"
    match = re.search(section, changelog, re.MULTILINE | re.DOTALL)
    if match is None:
        raise SystemExit("CHANGELOG.md has no Unreleased section")
    return match.group(1)


def bump(notes: str) -> str:
    """minor when the release breaks something, else patch (ubitofu is pre-1.0)."""
    return "minor" if re.search(r"^### Breaking Changes$", notes, re.MULTILINE) else "patch"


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


def _stage(_remote: str) -> str:
    # The release's own commit, not its tag: Renovate rebuilds a branch on a
    # new release before the release job has tagged it.
    commit = _release_commit()
    released = _run("git", "show", f"{commit}:pyproject.toml")
    entries = changelog_entries(released, Path("pyproject.toml").read_text())
    if not entries:
        return f"no runtime requirement changed since {_version()}; nothing to release"
    _run(KACL, "verify")
    notes = unreleased(Path("CHANGELOG.md").read_text())
    for entry in entries:
        _run(KACL, "add", "changed", entry, "--modify")
    version = _run("uv", "version", "--bump", bump(notes), "--frozen", "--short")
    _run(KACL, "release", version, "--modify", "--auto-link")
    return f"staged {version}"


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
    parser.add_argument("step", choices=["stage", "tag", "check-tag", "verify"])
    parser.add_argument("name", nargs="?", help="the tag, for check-tag")
    parser.add_argument("--remote", default="origin")
    arguments = parser.parse_args()
    if (arguments.step == "check-tag") != bool(arguments.name):
        parser.error("check-tag takes a tag, and nothing else does")
    if arguments.name:
        print(_check_tag(arguments.remote, arguments.name))
        return 0
    steps = {"stage": _stage, "tag": _tag, "verify": _verify}
    print(steps[arguments.step](arguments.remote))
    return 0


if __name__ == "__main__":
    sys.exit(main())
