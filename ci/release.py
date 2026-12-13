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
    uv run ci/release.py verify

stage runs on a pull request's branch. Renovate runs it as a post-upgrade
task, so a dependency or requires-python update carries its own release. It
compares the runtime dependencies and requires-python with the commit that
set the current version. When they differ it adds a CHANGELOG entry per change,
releases Unreleased with python-kacl and bumps the version with uv: minor when
Unreleased lists breaking changes, else patch. Otherwise it changes nothing.
The release then reaches main through the pull request's checks, the denylist
check among them.

tag runs on main after each merge. When the version in pyproject.toml has no
tag, it tags the commit that set that version and pushes the tag. The GitHub
mirror's release workflow publishes it to PyPI and as a GitHub release.

verify checks CHANGELOG.md against .kacl.yml, so stage can rely on it.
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
    _run("git", "tag", "-a", tag, "-m", f"ubitofu {tag}", commit)
    _run("git", "push", "-q", remote, f"refs/tags/{tag}")
    return f"pushed {tag} on {commit[:12]}; the GitHub mirror's release workflow publishes it"


def _verify(_remote: str) -> str:
    return _run(KACL, "verify")


def main() -> int:
    parser = argparse.ArgumentParser(description="Cut a ubitofu release.")
    parser.add_argument("step", choices=["stage", "tag", "verify"])
    parser.add_argument("--remote", default="origin")
    arguments = parser.parse_args()
    steps = {"stage": _stage, "tag": _tag, "verify": _verify}
    print(steps[arguments.step](arguments.remote))
    return 0


if __name__ == "__main__":
    sys.exit(main())
