#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
# /// script
# requires-python = ">=3.11"
# dependencies = ["packaging", "python-kacl==0.7.7"]
# ///
"""Cut a ubitofu release in two steps around its pull request.

    uv run ci/release.py prepare [--remote origin]
    uv run ci/release.py tag [--remote origin]
    uv run ci/release.py verify

prepare runs on an up-to-date main. It adds a CHANGELOG entry for each
runtime dependency or requires-python change since the last tag, then
releases Unreleased with python-kacl and bumps the version with uv: minor
when Unreleased lists breaking changes, else patch. It commits that on a
release-X.Y.Z branch and pushes it, so the release reaches main through a
pull request and the denylist check runs before the push mirror publishes it.

tag runs on main once that pull request has merged. It tags the release
commit and pushes the tag; the GitHub mirror's release workflow publishes it.

verify checks CHANGELOG.md against .kacl.yml, so prepare can rely on it.
"""

from __future__ import annotations

import argparse
import re
import subprocess
import sys
import tomllib
from pathlib import Path

from packaging.requirements import Requirement
from packaging.specifiers import SpecifierSet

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


def _run(*args: str) -> str:
    return subprocess.run(args, check=True, capture_output=True, text=True).stdout.strip()


def _prepare(remote: str) -> str:
    if _run("git", "status", "--porcelain"):
        raise SystemExit("the worktree has changes; release from a clean main")
    _run(KACL, "verify")
    tag = _run("git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", "HEAD")
    released = _run("git", "show", f"{tag}:pyproject.toml")
    entries = changelog_entries(released, Path("pyproject.toml").read_text())
    notes = unreleased(Path("CHANGELOG.md").read_text())
    if not entries and not notes.strip():
        raise SystemExit(f"nothing to release: Unreleased is empty and {tag} has the same runtime")
    for entry in entries:
        _run(KACL, "add", "changed", entry, "--modify")
    version = _run("uv", "version", "--bump", bump(notes), "--frozen", "--short")
    _run(KACL, "release", version, "--modify", "--auto-link")
    branch = f"release-{version}"
    _run("git", "switch", "-c", branch)
    _run("git", "commit", "-qam", f"release: v{version}")
    _run("git", "push", "-q", remote, f"HEAD:refs/heads/{branch}")
    return f"pushed {branch}; merge its pull request, then run: uv run ci/release.py tag"


def _tag(remote: str) -> str:
    tag = f"v{_run('uv', 'version', '--short')}"
    _run("git", "fetch", "-q", remote, "main")
    if _run("git", "rev-parse", "HEAD") != _run("git", "rev-parse", "FETCH_HEAD"):
        raise SystemExit(f"HEAD is not {remote}/main; check out the merged main first")
    subject = _run("git", "log", "-1", "--format=%s")
    if subject != f"release: {tag}":
        raise SystemExit(f"main's tip is {subject!r}, not the release: {tag} commit")
    _run("git", "tag", "-a", tag, "-m", f"ubitofu {tag}")
    _run("git", "push", "-q", remote, f"refs/tags/{tag}")
    return f"pushed {tag}; the GitHub mirror's release workflow publishes it"


def _verify(_remote: str) -> str:
    return _run(KACL, "verify")


def main() -> int:
    parser = argparse.ArgumentParser(description="Cut a ubitofu release.")
    parser.add_argument("step", choices=["prepare", "tag", "verify"])
    parser.add_argument("--remote", default="origin")
    arguments = parser.parse_args()
    steps = {"prepare": _prepare, "tag": _tag, "verify": _verify}
    print(steps[arguments.step](arguments.remote))
    return 0


if __name__ == "__main__":
    sys.exit(main())
