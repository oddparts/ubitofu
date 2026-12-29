#!/usr/bin/env python3
"""Record what a passing nightly tested in compat.json, and propose it.

    python3 ci/compat_list.py PROVIDER_COMMIT SDK_COMMIT [--push]

compat.json has the shape the project's web page renders. Unlike
internal/compat/compat.json, which a release ships, it names the commits the
night ran. The proposal is one pull request that each later night rewrites.
"""

import argparse
import json
import os
import subprocess
import tempfile
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SOURCE = os.environ.get("SOURCE_URL", "https://github.com/oddparts")
BRANCH = "compat-list"
FILE = "compat.json"
TITLE = "compat: record the versions the nightly passed on"


def git(*args: str, cwd: Path | None = None) -> str:
    return subprocess.run(
        ["git", *args], cwd=cwd or ROOT, check=True, text=True, stdout=subprocess.PIPE
    ).stdout.strip()


def version(repository: Path, commit: str) -> str:
    """A commit as its release, or as the distance from the last one: 1.2.3-4-gabcdef0."""
    return git("describe", "--tags", "--match", "v*", commit, cwd=repository).removeprefix("v")


def upstream_version(name: str, commit: str) -> str:
    with tempfile.TemporaryDirectory() as directory:
        git("clone", "--quiet", "--bare", "--filter=blob:none", f"{SOURCE}/{name}", directory)
        return version(Path(directory), commit)


def compat_list(provider: str, sdk: str) -> str:
    pinned = json.loads((ROOT / "internal/compat/compat.json").read_text())
    tested = pinned | {
        "provider": upstream_version("terraform-provider-unifi", provider),
        "go_unifi": "v" + upstream_version("go-unifi", sdk),
    }
    return json.dumps([{"ubitofu": version(ROOT, "HEAD"), "list": tested}], indent=2) + "\n"


def current(ref: str) -> str | None:
    shown = subprocess.run(
        ["git", "show", f"{ref}:{FILE}"], cwd=ROOT, text=True, capture_output=True
    )
    return shown.stdout if shown.returncode == 0 else None


def tested(text: str | None) -> list[object]:
    """What a list says was tested. A new ubitofu commit alone is not news."""
    return [row["list"] for row in json.loads(text)] if text else []


def open_pull() -> None:
    api, repository = os.environ["GITHUB_API_URL"], os.environ["GITHUB_REPOSITORY"]
    body = "The nightly live tests passed on these versions, with every supported controller."
    request = urllib.request.Request(
        f"{api}/repos/{repository}/pulls",
        data=json.dumps({"title": TITLE, "head": BRANCH, "base": "main", "body": body}).encode(),
        headers={
            "Authorization": f"token {os.environ['TOKEN']}",
            "Content-Type": "application/json",
        },
    )
    try:
        urllib.request.urlopen(request, timeout=30).close()
    except urllib.error.HTTPError as error:
        # The pull request an earlier night opened shows the new commit.
        if "already exists" not in error.read().decode():
            raise


def propose(text: str) -> bool:
    """Push the list and see that a pull request shows it. False when it is not news."""
    subprocess.run(
        ["git", "fetch", "--quiet", "origin", BRANCH], cwd=ROOT, stderr=subprocess.DEVNULL
    )
    if tested(text) == tested(current("origin/main")):
        return False
    if tested(text) != tested(current(f"origin/{BRANCH}")):
        (ROOT / FILE).write_text(text)
        git("add", FILE)
        git("commit", "--quiet", "-m", TITLE)
        git("push", "--quiet", "--force", "origin", f"HEAD:refs/heads/{BRANCH}")
    open_pull()
    return True


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("provider")
    parser.add_argument("sdk")
    parser.add_argument("--push", action="store_true")
    args = parser.parse_args()
    text = compat_list(args.provider, args.sdk)
    print(text)
    if args.push:
        print("proposed" if propose(text) else "main already says so")


if __name__ == "__main__":
    main()
