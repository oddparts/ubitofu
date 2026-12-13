#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
# /// script
# requires-python = ">=3.11"
# dependencies = ["packaging"]
# ///
"""Print the Python minor versions requires-python allows, oldest first.

The workflows test and check wheels for exactly these versions, so widening
requires-python is the only edit a new CPython needs. With a file argument,
write them there as workflow outputs instead: all, oldest, newest, and ends
(the oldest and newest, as one list).
"""

import json
import sys
import tomllib
from pathlib import Path

from packaging.specifiers import SpecifierSet

PYPROJECT = Path(__file__).resolve().parents[1] / "pyproject.toml"


def supported() -> list[str]:
    with PYPROJECT.open("rb") as source:
        spec = SpecifierSet(tomllib.load(source)["project"]["requires-python"])
    return [f"3.{minor}" for minor in range(30) if f"3.{minor}" in spec]


if __name__ == "__main__":
    versions = supported()
    if len(sys.argv) < 2:
        print(*versions)
        sys.exit(0)
    ends = sorted({versions[0], versions[-1]}, key=versions.index)
    with open(sys.argv[1], "a") as output:
        print(f"all={json.dumps(versions)}", file=output)
        print(f"oldest={versions[0]}", file=output)
        print(f"newest={versions[-1]}", file=output)
        print(f"ends={json.dumps(ends)}", file=output)
