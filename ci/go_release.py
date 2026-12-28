#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Build the Go release binaries and their SHA256SUMS.

    python3 ci/go_release.py v1.0.0 dist

The same tag, source and Go release give the same bytes in any directory.
"""

import hashlib
import os
import re
import subprocess
import sys
from pathlib import Path

REPOSITORY = Path(__file__).resolve().parents[1]
TARGETS = (("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64"))
# v0.x tags release the Python package.
TAG = re.compile(r"v[1-9][0-9]*\.[0-9]+\.[0-9]+")


def build(tag: str, out: Path) -> None:
    if not TAG.fullmatch(tag):
        raise SystemExit(f"{tag}: Go binaries are released only for vX.Y.Z tags from v1.0.0")
    out = out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    sums = []
    for goos, goarch in TARGETS:
        binary = out / f"ubitofu_{tag[1:]}_{goos}_{goarch}"
        # -buildvcs=false: how much history a clone has must not change the bytes.
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false",
             "-ldflags", f"-s -w -X main.version={tag}", "-o", str(binary), "./cmd/ubitofu"],
            cwd=REPOSITORY, check=True,
            env={**os.environ, "CGO_ENABLED": "0", "GOOS": goos, "GOARCH": goarch},
        )
        sums.append(f"{hashlib.sha256(binary.read_bytes()).hexdigest()}  {binary.name}\n")
    (out / "SHA256SUMS").write_text("".join(sums))


if __name__ == "__main__":
    if len(sys.argv) != 3:
        raise SystemExit("usage: go_release.py TAG DIRECTORY")
    build(sys.argv[1], Path(sys.argv[2]))
