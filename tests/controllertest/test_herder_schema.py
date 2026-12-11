# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""The vendored herder schemas are the pinned release's, unedited (unmarked).

Offline on purpose: SHA256SUMS was written from the release tag by
tools/vendor_herder_schema.py, and these tests only compare the files against
it. A hand edit, a partial re-vendor or a pin bump without one fails here.
"""
import hashlib
import json
from pathlib import Path

import pytest
from jsonschema import Draft202012Validator

from . import pins
from .herder import EVENT_SCHEMAS, REQUEST_SCHEMA, SCHEMA_DIR, schema_errors

# Written by the vendoring script, not by upstream.
_RECORDS = {"SHA256SUMS", "UPSTREAM"}

# Valid documents of each kind, named <schema>[-<variant>].json. Local rather
# than upstream's examples, whose realistic device keys trip secret scanning;
# every key-shaped value here is zeros.
_DOCUMENTS = Path(__file__).parent / "testdata" / "herder_documents"


def _recorded() -> dict[str, str]:
    sums = {}
    for line in (SCHEMA_DIR / "SHA256SUMS").read_text().splitlines():
        digest, path = line.split("  ", 1)
        sums[path] = digest
    return sums


def _upstream() -> dict[str, str]:
    lines = (SCHEMA_DIR / "UPSTREAM").read_text().splitlines()
    return dict(line.split(": ", 1) for line in lines)


def _vendored() -> list[str]:
    return sorted(
        path.relative_to(SCHEMA_DIR).as_posix()
        for path in SCHEMA_DIR.rglob("*")
        if path.is_file() and path.name not in _RECORDS
    )


def _documents() -> list[Path]:
    return sorted(_DOCUMENTS.glob("*.json"))


def test_the_schemas_come_from_the_pinned_release():
    # The binary the harness runs is checked against pins.EMU_VERSION, so the
    # schemas it is held to must come from the same tag.
    upstream = _upstream()
    assert upstream["repository"] == "github.com/jamesbraid/unifi-emu"
    assert upstream["tag"] == f"v{pins.EMU_VERSION}", (
        "re-vendor with tools/vendor_herder_schema.py after bumping the pin"
    )


def test_every_vendored_file_is_recorded():
    assert _vendored() == sorted(_recorded())


@pytest.mark.parametrize("path", sorted(_recorded()))
def test_a_vendored_file_matches_its_recorded_digest(path):
    digest = hashlib.sha256((SCHEMA_DIR / path).read_bytes()).hexdigest()
    assert digest == _recorded()[path], (
        f"{path} differs from unifi-emu {_upstream()['tag']} — re-vendor it rather than edit it"
    )


@pytest.mark.parametrize("name", [REQUEST_SCHEMA, *EVENT_SCHEMAS])
def test_each_schema_is_valid_draft_2020_12(name):
    Draft202012Validator.check_schema(json.loads((SCHEMA_DIR / f"{name}.schema.json").read_text()))


def test_each_schema_has_a_document():
    covered = {path.stem.split("-")[0] for path in _documents()}
    assert covered == {REQUEST_SCHEMA, *EVENT_SCHEMAS}


@pytest.mark.parametrize("document", _documents(), ids=lambda path: path.name)
def test_a_valid_document_passes_its_schema(document):
    name = document.stem.split("-")[0]
    assert schema_errors(name, json.loads(document.read_text())) == []
