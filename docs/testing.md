# Testing ubitofu

ubitofu supports the CPython versions `requires-python` in `pyproject.toml`
allows, on macOS and Linux. The workflows read that range rather than naming
versions, so Renovate widening it is the whole change for a new CPython. Pull
requests run on the forge on the oldest and newest supported Python, and check
that every supported Python gets wheels for the runtime dependencies on Linux
and macOS. The GitHub matrix runs every supported Python on Linux x86-64, the
oldest and newest on macOS arm64, and the oldest on Linux arm64. Windows is
unsupported because the worktree lock depends on `fcntl`.

A release is staged on a pull request. A Renovate update that changes a runtime
dependency or `requires-python` runs `uv run ci/release.py stage` on its branch: it adds the
CHANGELOG entries, releases Unreleased with python-kacl and bumps the version
in `pyproject.toml` with `uv version`. The pull request's checks run on that
release like any other change. A person releases the same way: run `stage` on a
pull request's branch.

After the merge, dispatch `go-live` with its default inputs on a branch whose tip
is the commit that set the version, then run the `cut release` workflow on main.
It tags that commit if the newest result of each `ci` check and of that live run
is a success, and otherwise lists what is missing. The GitHub mirror's release
workflow publishes the tag and refuses one made any other way.

OpenTofu contract and integration tests target OpenTofu 1.12.x. The JSON adapter
accepts format major version 1 and validates every field ubitofu uses.

## Local verification

Install the development dependencies into an isolated environment:

```console
python3 -m venv .venv
.venv/bin/python -m pip install -c ci/constraints.txt -e '.[dev,controller]'
```

Run the default local gate:

```console
.venv/bin/python -m ruff check .
.venv/bin/python -m mypy src
.venv/bin/python -m pytest -q
.venv/bin/python -m pytest proofs/test_hcl_parser_proof.py -q
.venv/bin/python ci/mutation_gate.py check
git diff --check
```

The repository's pytest configuration excludes tests marked `controller` from
the default run. A focused command may name the files under active development,
for example:

```console
.venv/bin/python -m pytest tests/test_cli.py tests/test_pipeline.py \
  tests/test_integration.py tests/test_reconcile_planner.py \
  tests/test_reconcile_renderer.py -q
```

`trial/run-guide.sh` runs every `sh` block of `docs/trial.md` as written and
checks what came out. It needs Docker and `ubitofu`, `tofu`, `git` and `go` on the
path. `PROVIDER_BIN` names a provider binary to use in place of the release. The
`trial` workflow runs it when the guide or its files change, and every night.

`trial/run-capture.sh` needs `ubitofu-capture`, `curl` and `jq` as well, and port
3000 free. It starts the same controller and a throwaway Forgejo, edits UniFi and
checks which captures merge, which wait for a person and when an apply is refused.
The same workflow runs it.

## Package verification

Build both distribution forms and test installation from the resulting
artifacts before preparing a release:

```console
.venv/bin/python -m build
.venv/bin/python -m pytest tests/test_packaging.py -q
```

The boundary CI jobs install the wheel and source distribution rather than
testing only an editable checkout.

## Controller scenarios

Controller tests live under `tests/controllertest` and require either a pinned
testcontainers image or an explicitly supplied controller. They are marked
`controller`. UniFi OS Server-only cases also carry `uos`. Emulated-device
cases carry `herder` and require a Docker socket plus the pinned herder binary.

Run all configured controller scenarios with:

```console
.venv/bin/python -m pytest -m controller tests/controllertest -q
```

To require the emulated-device cases instead of skipping them, set
`UNIFI_TEST_HERDER_BIN` to the `unifi-emu-herder` release pinned in
`tests/controllertest/pins.py`. CI and release proof runs also set
`UNIFI_TEST_REQUIRE=1`, which turns any unavailable required flavor into a
failure.

The harness checks the request it sends the herder, and every event it reads
back, against the JSON Schemas from that same unifi-emu release, vendored in
`tests/controllertest/herder_schema`. When you bump `EMU_VERSION`, re-vendor
them from a unifi-emu clone that has the new tag:

```console
.venv/bin/python tools/vendor_herder_schema.py ~/src/unifi-emu
```

The unit suite fails until you do: it compares each vendored file with the
digest recorded from the tag, and the recorded tag with the pin.

The controller contract uses flavor-specific environment variables such as
`UNIFI_TEST_<FLAVOR>_URL`, `UNIFI_TEST_<FLAVOR>_IMAGE`,
`UNIFI_TEST_EXPECT_VERSION`, and `UNIFI_TEST_REQUIRE`. See the fixtures in
`tests/controllertest` for the accepted flavor names and required credentials.
Unavailable scenarios are unrun, not counted as passing evidence.

The Network 11 scenarios run on UniFi OS Server 6, with the provider release
pinned in `tests/controllertest/pins.py`. One adopts a fresh Network 11 site.
Another adopts a Network 10.6 site, upgrades the controller in place, and
follows the id re-key with `ubitofu rekey`, checking every mapping against the
controller's own migration table. A third adopts the 10.6 site with the
previous provider release and moves to the pinned one only after the upgrade,
so rekey reads state an older release wrote. Each boots with the runtime
contract the image declares in its `org.unifi-containers.runtime` label. Run
them with:

```console
.venv/bin/python -m pytest -m uos tests/controllertest/test_scenarios_uos6.py
```

Use `UNIFI_TEST_SEEDED_URL` with real hardware only on a trusted, isolated test
network. The test harness disables TLS certificate verification and may send
administrator credentials to that URL. Production ubitofu still verifies TLS
by default.

The ordinary deterministic suite covers no-op reconciliation, UI-only capture,
independent HCL and UI changes, a same-field conflict, forbidden device
creation, endpoint absence, and health degradation using immutable snapshots or
mock transports. These tests are not live-controller evidence.

The controller suite proves classic and UniFi OS authentication, version and
readiness pins, fail-closed coverage, forbidden device creation, power
supervisor handling, and error classification. The herder cases adopt exact
emulated MACs and retain them in the provider-shaped generation snapshot. The
seeded UniFi OS and herder snapshots both confirm that unrelated coverage gaps
produce no committable candidates or worktree writes.

Apply-backed no-op and write scenarios remain parked on the provider import
defects and incomplete supported coverage tracked in
`docs/provider-import-bugs.md`. Unavailable or parked scenarios are unrun, not
passing release evidence.

## Go live tests

`livetest/` runs the Go ubitofu, OpenTofu and the released provider against
throwaway controllers. It needs Docker and `tofu`, and `UNIFI_TEST_HERDER_BIN`
for the device tests. `UNIFI_LIVE_LINE` is `10` or `11`:

```console
cd livetest && UNIFI_LIVE_LINE=10 go test -count=1 -v -timeout 85m ./...
```

If Docker itself runs in a container, lift that container's process limit
(`podman run --pids-limit=-1`). Podman allows 2048 by default, and the Network 11
line needs up to 2800: the Network application then dies and every request gets
HTTP 502.

`UNIFI_LIVE_IMAGE` tests another controller image, such as an early release built
locally.

To test unreleased changes together, point `UNIFI_LIVE_PROVIDER_DIR` at a
checkout of terraform-provider-unifi, and `UNIFI_LIVE_SDK_DIR` at one of go-unifi
to build both the provider and ubitofu against it. The provider gets the version
`999.0.0-g<commit>`. The first lines of the log name the commits, and
every `tofu init` checks that it installed that build. The `go-live` workflow
does the same for its `provider_ref` and `sdk_ref` inputs, and every night for
the main branches of all three. It reads the other two repositories from GitHub.
To test a commit that is not there yet, run `livetest/push-source.sh <checkout>
<commit>` and give the workflow the `live-src/` branch it prints.

A night that passed on every controller proposes `compat.json`, which lists the
controller images and the versions of all three it tested. One pull request is
rewritten each time. A failing night changes nothing.

## Mutation testing

Full mutation testing runs only in CI on the canonical forge. Do not start a
full local mutmut run: it is expensive and its worker artifacts are easy to
leave behind. Local work uses focused pytest commands and the non-mutating
consistency check:

```console
.venv/bin/python ci/mutation_gate.py check
```

That command verifies that the pyproject mutation scope and the per-change
module selection agree. On pull requests, the `mutation-pr` job diffs the
change against its target branch, runs the mutants for the correctness
modules it touched, and fails only when a mutant on a line the change touched
survives. Survivors elsewhere in those modules are printed for information
and belong to the weekly sweep. After a local `pr` run,
`python ci/mutation_gate.py pr-report` repeats that verdict from the existing
`mutants/` directory without mutating again.

### Full proof

The weekly schedule and manual dispatches of the `ci` workflow run one
serialized chain of jobs:

```text
forge-test -> controller -> mutation-sweep
```

The baseline and live-controller jobs must pass before the full mutation
sweep starts. Pushes to main run only the baseline jobs. Full mutmut runs
remain server-only. To prove a candidate branch, dispatch the `ci` workflow
on it from the forge's Actions tab.

Inspect the terminal mutation log rather than only the workflow headline. It
must report total, killed, survived, timeout, no-tests, suspicious, skipped,
segfault, and interrupted or not-checked results. The gate requires a mutation
score of at least 80 percent.

## Cutover contract checks

Before declaring the 0.10 command switch complete, confirm that removed runtime
paths survive only in historical changelog text or explicit removal tests:

```console
rg -n 'run_reconcile\(.*check|--check|cmd_verify|cmd_enumerate|hcl_surgeon|reporter' \
  src tests README.md pyproject.toml
```

Also exercise the CLI and receipt tests. They prove the seven-operation public
surface, common 0/1/2/3 exits, owner-only mode-0600 output, output/input collision
checks, and human/JSON projections of the same typed result.
