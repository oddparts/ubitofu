#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Build the Go release binaries, their SHA256SUMS and a wheel for each.

    python3 ci/go_release.py vX.Y.Z dist

Wheels go in dist/wheels, so that directory holds only what PyPI takes.
The same tag, source and Go release give the same bytes in any directory.
"""

import base64
import hashlib
import os
import re
import stat
import subprocess
import sys
import tomllib
import zipfile
from pathlib import Path

REPOSITORY = Path(__file__).resolve().parents[1]
# Each target and its wheel platform tags. The Linux binaries are static, so one
# serves glibc and musl. Go 1.27 needs macOS 13: https://go.dev/doc/go1.27#darwin
TARGETS = {
    ("linux", "amd64"): "manylinux_2_17_x86_64.manylinux2014_x86_64.musllinux_1_1_x86_64",
    ("linux", "arm64"): "manylinux_2_17_aarch64.manylinux2014_aarch64.musllinux_1_1_aarch64",
    ("darwin", "amd64"): "macosx_13_0_x86_64",
    ("darwin", "arm64"): "macosx_13_0_arm64",
}
TAG = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+")


def wheel(version: str, platform: str, binary: Path, out: Path) -> Path:
    """Wrap a binary in a wheel that installs it on PATH as ``ubitofu``."""
    project = tomllib.loads((REPOSITORY / "pyproject.toml").read_text())["project"]
    info = f"ubitofu-{version}.dist-info"
    metadata = [
        "Metadata-Version: 2.4",
        f"Name: {project['name']}",
        f"Version: {version}",
        f"Summary: {project['description']}",
        f"Author: {', '.join(author['name'] for author in project['authors'])}",
        f"License-Expression: {project['license']}",
        "License-File: LICENSE",
        *(f"Project-URL: {name}, {url}" for name, url in project["urls"].items()),
        f"Keywords: {','.join(project['keywords'])}",
        *(f"Classifier: {classifier}" for classifier in project["classifiers"]),
        # Sorted, as setuptools writes it in the Python releases.
        f"Requires-Python: {','.join(sorted(project['requires-python'].split(',')))}",
        "Description-Content-Type: text/markdown",
        "",
        (REPOSITORY / project["readme"]).read_text(),
    ]
    tags = "".join(f"Tag: py3-none-{each}\n" for each in platform.split("."))
    script = f"ubitofu-{version}.data/scripts/ubitofu"
    files = {
        script: binary.read_bytes(),
        f"{info}/METADATA": "\n".join(metadata).encode(),
        f"{info}/WHEEL": (
            f"Wheel-Version: 1.0\nGenerator: go_release.py\nRoot-Is-Purelib: false\n{tags}"
        ).encode(),
        f"{info}/licenses/LICENSE": (REPOSITORY / "LICENSE").read_bytes(),
    }
    record = ""
    for name, data in sorted(files.items()):
        digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()
        record += f"{name},sha256={digest},{len(data)}\n"
    files[f"{info}/RECORD"] = f"{record}{info}/RECORD,,\n".encode()
    path = out / f"ubitofu-{version}-py3-none-{platform}.whl"
    with zipfile.ZipFile(path, "w") as archive:
        # Sorted, with RECORD last. ZipInfo's fixed 1980 date keeps rebuilds identical.
        for name in sorted(files, key=lambda each: (each.endswith("/RECORD"), each)):
            entry = zipfile.ZipInfo(name)
            entry.create_system = 3  # Unix, so installers honour the mode
            entry.external_attr = (stat.S_IFREG | (0o755 if name == script else 0o644)) << 16
            archive.writestr(entry, files[name], zipfile.ZIP_DEFLATED)
    return path


def build(tag: str, out: Path) -> None:
    if not TAG.fullmatch(tag):
        raise SystemExit(f"{tag}: not a vX.Y.Z tag")
    out = out.resolve()
    wheels = out / "wheels"
    wheels.mkdir(parents=True, exist_ok=True)
    sums = []
    for (goos, goarch), platform in TARGETS.items():
        binary = out / f"ubitofu_{tag[1:]}_{goos}_{goarch}"
        # -buildvcs=false: how much history a clone has must not change the bytes.
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false",
             "-ldflags", f"-s -w -X main.version={tag}", "-o", str(binary), "./cmd/ubitofu"],
            cwd=REPOSITORY, check=True,
            env={**os.environ, "CGO_ENABLED": "0", "GOOS": goos, "GOARCH": goarch},
        )
        sums.append(f"{hashlib.sha256(binary.read_bytes()).hexdigest()}  {binary.name}\n")
        wheel(tag[1:], platform, binary, wheels)
    (out / "SHA256SUMS").write_text("".join(sums))


if __name__ == "__main__":
    if len(sys.argv) != 3:
        raise SystemExit("usage: go_release.py TAG DIRECTORY")
    build(sys.argv[1], Path(sys.argv[2]))
