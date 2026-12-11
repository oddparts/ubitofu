# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Re-vendor unifi-emu's herder JSON Schemas from a release tag.

    python tools/vendor_herder_schema.py ~/src/unifi-emu [0.6.1]

The version defaults to pins.EMU_VERSION, so the usual flow is: bump the pin,
run this against a local unifi-emu clone that has the tag, commit the result.
Files are read with `git show <tag>:<path>`, never from the clone's working
tree, so a checkout on some other branch still vendors exactly what the tag
holds.

Only the *.schema.json files are taken. The release's examples carry
realistic-looking device keys that secret scanners flag, so the unit suite
keeps its own fixtures instead. The SHA256SUMS written beside the schemas are
what the unit suite checks them against; it never runs this script or fetches
anything.
"""

from __future__ import annotations

import hashlib
import runpy
import shutil
import subprocess
import sys
from pathlib import Path

REPOSITORY = "github.com/jamesbraid/unifi-emu"
UPSTREAM_DIR = "herder/schema"
ROOT = Path(__file__).resolve().parents[1]
PINS = ROOT / "tests" / "controllertest" / "pins.py"
TARGET = ROOT / "tests" / "controllertest" / "herder_schema"


def git(clone: Path, *args: str) -> bytes:
    return subprocess.run(
        ["git", "-C", str(clone), *args], check=True, capture_output=True
    ).stdout


def main(argv: list[str]) -> int:
    if len(argv) not in (1, 2):
        print("usage: " + __doc__.strip().splitlines()[2].strip(), file=sys.stderr)
        return 2
    clone = Path(argv[0]).expanduser()
    version = argv[1] if len(argv) == 2 else runpy.run_path(str(PINS))["EMU_VERSION"]
    tag = f"v{version}"
    commit = git(clone, "rev-parse", f"{tag}^{{commit}}").decode().strip()
    paths = [
        path
        for path in git(clone, "ls-tree", "--name-only", tag, UPSTREAM_DIR + "/").decode().split()
        if path.endswith(".schema.json")
    ]
    if not paths:
        print(f"{tag} has no schemas in {UPSTREAM_DIR}", file=sys.stderr)
        return 1

    if TARGET.exists():
        shutil.rmtree(TARGET)
    sums = []
    for path in sorted(paths):
        content = git(clone, "show", f"{tag}:{path}")
        relative = path.removeprefix(UPSTREAM_DIR + "/")
        TARGET.mkdir(parents=True, exist_ok=True)
        (TARGET / relative).write_bytes(content)
        sums.append(f"{hashlib.sha256(content).hexdigest()}  {relative}\n")
    (TARGET / "SHA256SUMS").write_text("".join(sums))
    (TARGET / "UPSTREAM").write_text(
        f"repository: {REPOSITORY}\n"
        f"tag: {tag}\n"
        f"commit: {commit}\n"
        f"path: {UPSTREAM_DIR}\n"
    )
    print(f"vendored {len(paths)} files from {tag} ({commit[:12]}) into {TARGET.relative_to(ROOT)}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
