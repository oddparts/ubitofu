# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""The Go release binaries are static, stamped with the tag and packaged as wheels."""

from __future__ import annotations

import base64
import hashlib
import importlib.util
import zipfile
from email.parser import Parser
from pathlib import Path

import pytest

REPOSITORY = Path(__file__).resolve().parents[1]


def _load(name: str):
    spec = importlib.util.spec_from_file_location(name, REPOSITORY / "ci" / f"{name}.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


go_release = _load("go_release")


@pytest.mark.parametrize("tag", ["1.2.3", "v1.2.3-rc1", "v1.2", "main"])
def test_no_binaries_for_malformed_tags(tag, tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(go_release.subprocess, "run", lambda *a, **k: pytest.fail("built"))

    with pytest.raises(SystemExit):
        go_release.build(tag, tmp_path / "dist")

    assert not (tmp_path / "dist").exists()


def test_each_target_is_static_stamped_and_summed(tmp_path, monkeypatch) -> None:
    built = []

    def compile_(args, *, env, **_kwargs) -> None:
        assert "-trimpath" in args
        assert "-X main.version=v1.2.3" in args[args.index("-ldflags") + 1]
        assert env["CGO_ENABLED"] == "0"
        built.append((env["GOOS"], env["GOARCH"]))
        Path(args[args.index("-o") + 1]).write_text(env["GOOS"] + env["GOARCH"])

    monkeypatch.setattr(go_release.subprocess, "run", compile_)

    go_release.build("v1.2.3", tmp_path)

    assert built == [
        ("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64")
    ]
    assert (tmp_path / "SHA256SUMS").read_text().splitlines() == [
        f"{hashlib.sha256((os_ + arch).encode()).hexdigest()}  ubitofu_1.2.3_{os_}_{arch}"
        for os_, arch in built
    ]
    assert sorted(p.name for p in (tmp_path / "wheels").iterdir()) == sorted(
        f"ubitofu-1.2.3-py3-none-{platform}.whl" for platform in go_release.TARGETS.values()
    )


def test_wheel_installs_the_binary_as_a_script(tmp_path) -> None:
    binary = tmp_path / "binary"
    binary.write_bytes(b"\x7fELF fake")

    path = go_release.wheel("1.2.3", "linux_x.musllinux_x", binary, tmp_path)
    first = path.read_bytes()
    assert go_release.wheel("1.2.3", "linux_x.musllinux_x", binary, tmp_path).read_bytes() == first

    assert path.name == "ubitofu-1.2.3-py3-none-linux_x.musllinux_x.whl"
    with zipfile.ZipFile(path) as archive:
        contents = {entry.filename: archive.read(entry) for entry in archive.infolist()}
        modes = {entry.filename: entry.external_attr >> 16 for entry in archive.infolist()}
    info = "ubitofu-1.2.3.dist-info"
    script = "ubitofu-1.2.3.data/scripts/ubitofu"
    record = f"{info}/RECORD"
    assert list(contents) == [
        script, f"{info}/METADATA", f"{info}/WHEEL", f"{info}/licenses/LICENSE", record
    ]
    assert contents[script] == b"\x7fELF fake"
    assert modes[script] == 0o100755
    assert contents[f"{info}/WHEEL"].decode().splitlines()[-3:] == [
        "Root-Is-Purelib: false", "Tag: py3-none-linux_x", "Tag: py3-none-musllinux_x"
    ]
    metadata = Parser().parsestr(contents[f"{info}/METADATA"].decode())
    assert metadata["Name"] == "ubitofu"
    assert metadata["Version"] == "1.2.3"
    assert metadata["Requires-Python"] == ">=3.11"
    assert metadata["Requires-Dist"] is None
    assert metadata.get_payload().strip()
    rows = [line.split(",") for line in contents[record].decode().splitlines()]
    assert rows.pop() == [record, "", ""]
    assert rows == [
        [
            name,
            "sha256=" + base64.urlsafe_b64encode(hashlib.sha256(data).digest()).decode()[:-1],
            str(len(data)),
        ]
        for name, data in contents.items()
        if name != record
    ]
