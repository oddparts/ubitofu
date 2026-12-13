# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""The release tool turns runtime requirement changes into CHANGELOG entries."""

from __future__ import annotations

from ci.release import bump, changelog_entries, unreleased


def _pyproject(requires_python: str, *deps: str) -> str:
    listed = ", ".join(f'"{dep}"' for dep in deps)
    return f'[project]\nname = "ubitofu"\nrequires-python = "{requires_python}"\n' + (
        f"dependencies = [{listed}]\n"
    )


def test_nothing_to_release_when_runtime_requirements_are_unchanged() -> None:
    old = _pyproject(">=3.11,<3.15", "httpx>=0.27", "tree-sitter==0.26.0")
    new = old.replace('name = "ubitofu"', 'name = "ubitofu"\ndescription = "x"')

    assert changelog_entries(old, new) == []


def test_a_widened_python_range_names_the_new_version() -> None:
    old = _pyproject(">=3.11,<3.15", "tree-sitter==0.27.0")
    new = _pyproject(">=3.11,<3.16", "tree-sitter==0.27.0")

    assert changelog_entries(old, new) == ["ubitofu installs on Python 3.15."]


def test_a_raised_floor_names_the_dropped_version() -> None:
    old = _pyproject(">=3.11,<3.16")
    new = _pyproject(">=3.12,<3.16")

    assert changelog_entries(old, new) == ["ubitofu no longer installs on Python 3.11."]


def test_dependency_changes_are_described_one_per_line() -> None:
    old = _pyproject(">=3.11,<3.15", "httpx>=0.27", "tree-sitter==0.26.0", "gone==1.0")
    new = _pyproject(">=3.11,<3.15", "httpx>=0.28", "tree-sitter==0.27.0", "fresh==2.0")

    assert changelog_entries(old, new) == [
        "Requires fresh 2.0.",
        "No longer requires gone.",
        "Requires httpx `>=0.28`, up from `>=0.27`.",
        "Requires tree-sitter 0.27.0, up from 0.26.0.",
    ]


def test_breaking_changes_bump_the_minor_version() -> None:
    assert bump("\n### Fixed\n\n- x\n") == "patch"
    assert bump("\n### Breaking Changes\n\n- x\n") == "minor"


def test_unreleased_reads_only_its_own_section() -> None:
    changelog = (
        "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- x\n\n"
        "## [0.1.0] - 2026-01-01\n\n- y\n"
    )

    assert unreleased(changelog) == "\n### Fixed\n\n- x\n\n"
