"""The compatibility list a passing nightly proposes."""

from __future__ import annotations

import importlib.util
import io
import json
import subprocess
import urllib.error
from pathlib import Path
from types import ModuleType

import pytest
import yaml

REPOSITORY = Path(__file__).resolve().parents[1]


def git(path: Path, *args: str) -> str:
    identity = ["-c", "user.name=t", "-c", "user.email=t@example.invalid"]
    return subprocess.run(
        ["git", *identity, *args], cwd=path, check=True, text=True, stdout=subprocess.PIPE
    ).stdout.strip()


def commit(path: Path, name: str, text: str) -> str:
    (path / name).parent.mkdir(parents=True, exist_ok=True)
    (path / name).write_text(text)
    git(path, "add", "-A")
    git(path, "commit", "-qm", "change")
    return git(path, "rev-parse", "HEAD")


@pytest.fixture
def lister(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> ModuleType:
    """ci/compat_list.py on a clone of small repositories, with the forge recorded."""
    spec = importlib.util.spec_from_file_location("compat_list", REPOSITORY / "ci/compat_list.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    for who in ("AUTHOR", "COMMITTER"):
        monkeypatch.setenv(f"GIT_{who}_NAME", "t")
        monkeypatch.setenv(f"GIT_{who}_EMAIL", "t@example.invalid")
    for name in ("ubitofu", "terraform-provider-unifi", "go-unifi"):
        source = tmp_path / name
        source.mkdir()
        git(source, "init", "-q", "-b", "main")
        commit(source, "a", "1")
        git(source, "tag", "v1.2.3")
    pinned = {"schema": 1, "controllers": {"10": "x:10.6.1-sim"}, "provider": "0", "go_unifi": "0"}
    commit(tmp_path / "ubitofu", "internal/compat/compat.json", json.dumps(pinned))
    git(tmp_path / "ubitofu", "config", "receive.denyCurrentBranch", "ignore")
    git(tmp_path, "clone", "-q", "ubitofu", "clone")
    monkeypatch.setattr(module, "ROOT", tmp_path / "clone")
    monkeypatch.setattr(module, "SOURCE", str(tmp_path))
    pulls: list[int] = []
    monkeypatch.setattr(module, "pulls", pulls, raising=False)
    monkeypatch.setattr(module, "open_pull", lambda: pulls.append(1))
    return module


def test_it_names_the_commits_that_were_tested(lister: ModuleType, tmp_path: Path) -> None:
    released = git(tmp_path / "go-unifi", "rev-parse", "HEAD")
    newer = commit(tmp_path / "terraform-provider-unifi", "a", "2")

    [row] = json.loads(lister.compat_list(newer, released))

    assert row["ubitofu"].startswith("1.2.3-1-g")
    assert row["list"] == {
        "schema": 1,
        "controllers": {"10": "x:10.6.1-sim"},
        "provider": f"1.2.3-1-g{newer[:7]}",
        "go_unifi": "v1.2.3",
    }


def test_one_branch_is_rewritten_and_nothing_new_is_not_proposed(
    lister: ModuleType, tmp_path: Path
) -> None:
    provider, sdk = tmp_path / "terraform-provider-unifi", tmp_path / "go-unifi"
    ubitofu = tmp_path / "ubitofu"

    def night() -> bool:
        git(tmp_path / "clone", "fetch", "-q", "origin")
        git(tmp_path / "clone", "checkout", "-q", "--detach", "origin/main")
        head = [git(source, "rev-parse", "HEAD") for source in (provider, sdk)]
        result: bool = lister.propose(lister.compat_list(*head))
        return result

    assert night()
    first = git(ubitofu, "rev-parse", "compat-list")
    assert night()
    assert git(ubitofu, "rev-parse", "compat-list") == first
    commit(sdk, "a", "2")
    assert night()
    assert git(ubitofu, "rev-list", "--count", "main..compat-list") == "1"
    assert git(ubitofu, "diff", "--name-only", "main", "compat-list") == "compat.json"
    assert len(lister.pulls) == 3

    git(ubitofu, "update-ref", "refs/heads/main", "compat-list")
    assert not night()
    assert len(lister.pulls) == 3


def test_an_open_pull_request_is_enough_and_any_other_refusal_is_not(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    spec = importlib.util.spec_from_file_location("compat_list", REPOSITORY / "ci/compat_list.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    for name in ("GITHUB_API_URL", "GITHUB_REPOSITORY", "TOKEN"):
        monkeypatch.setenv(name, "https://forge.invalid")

    def refuse(message: str) -> None:
        def answer(request: object, timeout: int) -> None:
            body = io.BytesIO(message.encode())
            raise urllib.error.HTTPError("u", 409, "Conflict", None, body)  # type: ignore[arg-type]

        monkeypatch.setattr(module.urllib.request, "urlopen", answer)

    refuse('{"message": "pull request already exists for these targets"}')
    module.open_pull()
    refuse('{"message": "forbidden"}')
    with pytest.raises(urllib.error.HTTPError):
        module.open_pull()


def test_only_a_passing_night_proposes() -> None:
    jobs = yaml.safe_load((REPOSITORY / ".forgejo/workflows/go-live.yml").read_text())["jobs"]

    assert set(jobs["compat"]["needs"]) == {"refs", "live"}
    # always() or failure() would run it after a failed test.
    assert jobs["compat"]["if"] == (
        "github.event_name == 'schedule' && github.server_url != 'https://github.com'"
    )
    assert jobs["live"]["env"] == {
        "PROVIDER_REF": "${{ needs.refs.outputs.provider }}",
        "SDK_REF": "${{ needs.refs.outputs.sdk }}",
    }
