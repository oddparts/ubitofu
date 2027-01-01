# Testing ubitofu

ubitofu is a static Go binary built for Linux and macOS (amd64 and arm64).
OpenTofu contract and live tests target OpenTofu 1.12.x.

## Local verification

Run the default local gate:

```console
test -z "$(gofmt -l .)"
go vet ./...
go test -race ./...
(cd livetest && go test -c -o /dev/null .)
uv run ci/release.py verify
uv run --with pytest --with pyyaml pytest -q ci
git diff --check
```

Cross-build all four release binaries and their platform wheels:

```console
python3 ci/go_release.py v0.0.0 dist
```

`trial/run-guide.sh` runs every `sh` block of `docs/trial.md` as written and
checks what came out. It needs Docker and `ubitofu`, `tofu`, `git` and `go` on
the path. `PROVIDER_BIN` names a provider binary to use in place of the release.
The `trial` workflow runs it when the guide or its files change, and every night.

`trial/run-capture.sh` needs `ubitofu-capture`, `curl` and `jq` as well, and
port 3000 free. It starts the same controller and a throwaway Forgejo, edits
UniFi and checks which captures merge, which wait for a person and when an apply
is refused. The same workflow runs it.

## Go live tests

`livetest/` runs `ubitofu`, `ubitofu-capture`, OpenTofu and the released
provider against throwaway controllers. It needs Docker and `tofu`, and
`UNIFI_TEST_HERDER_BIN` for the device tests. `UNIFI_LIVE_LINE` is `10` or `11`:

```console
cd livetest && UNIFI_LIVE_LINE=10 go test -count=1 -v -timeout 85m ./...
```

If Docker itself runs in a container, lift that container's process limit
(`podman run --pids-limit=-1`). Podman allows 2048 by default, and the Network 11
line needs up to 2800: the Network application then dies and every request gets
HTTP 502.

`UNIFI_LIVE_IMAGE` tests another controller image, such as an early release
built locally.

To test unreleased changes together, point `UNIFI_LIVE_PROVIDER_DIR` at a
checkout of `terraform-provider-unifi`, and `UNIFI_LIVE_SDK_DIR` at one of
`go-unifi` to build both the provider and `ubitofu` against it. The provider
gets the version `999.0.0-g<commit>`. The first lines of the log name the
commits, and every `tofu init` checks that it installed that build. The
`go-live` workflow does the same for its `provider_ref` and `sdk_ref` inputs,
and every night for the main branches of all three. It reads the other two
repositories from GitHub. To test a commit that is not there yet, run
`livetest/push-source.sh <checkout> <commit>` and give the workflow the
`live-src/` branch it prints.

A night that passed on every controller proposes `compat.json`, which lists the
controller images and the versions of all three it tested. One pull request is
rewritten each time. A failing night changes nothing.

## Releases

To cut a release, bump `version` in `pyproject.toml`, move the `Unreleased`
section of `CHANGELOG.md` into the new version heading, and merge to `main`.
Dispatch `go-live` with its default inputs on `main` at that commit, then run
the `cut release` workflow on `main`. It tags that commit once `ci / go`,
`ci / gitleaks`, and the full `go-live` run have passed. The GitHub mirror's
`release` workflow builds the static binaries and platform wheels with
`ci/go_release.py` and publishes them to PyPI and GitHub Releases.
