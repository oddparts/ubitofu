<p align="center">
  <img src="https://raw.githubusercontent.com/oddparts/ubitofu/main/assets/logo.png"
       alt="ubitofu mascot — a tofu block wearing a UniFi access point, holding an OpenTofu gear"
       width="220">
</p>

# ubitofu

ubitofu writes your live UniFi network out as OpenTofu code, and keeps that code
up to date when someone changes the network in the UniFi UI or phone app.

It is for people who run one or a few UniFi sites, keep them in git, and still
want to click. A change made in the UI becomes an edit to your `.tf` files that
you can review, instead of drift that the next apply undoes.

ubitofu only reads from the controller. It never runs `tofu apply`, never
changes state and never touches git. It is one program with no runtime to
install, for Linux and macOS.

**New here?** [Try it on a throwaway controller](docs/trial.md) in fifteen
minutes, then [adopt your own network](docs/adopting.md).

## How it works

ubitofu compares three things: your code, what OpenTofu last applied, and what
the controller has now.

| What changed | What ubitofu does |
| --- | --- |
| Only the controller | Writes the new value into your code |
| Only your code | Leaves it alone for your next apply |
| Both, to the same value | Nothing |
| Both, to different values | Leaves that object alone and shows you both values |
| An object was deleted in UniFi | Removes it from your code |
| An object is new in UniFi | Adds it to your code, with an `import` block |
| A setting your code does not mention | Tells you, and leaves the code alone |

One object that needs you does not hold up the others.

## Install

Download a release binary from
[GitHub Releases](https://github.com/oddparts/ubitofu/releases), install the
platform wheel with `uv tool install ubitofu` / `pip install ubitofu`, or build
from source with the Go version in [`go.mod`](go.mod) or later:

```console
go install oddparts.dev/ubitofu/cmd/ubitofu@latest
```

You also need [OpenTofu](https://opentofu.org/docs/intro/install/).
`ubitofu doctor` says so if yours is too old.

For upgrading an existing OpenTofu state across UniFi Network 10 to 11 ID
re-keying, the earlier Python `ubitofu rekey` command remains available in
[`v0.12.0`](https://github.com/oddparts/ubitofu/releases/tag/v0.12.0).

## Start with an existing network

Read [the adoption guide](docs/adopting.md) first if people depend on the
network. In short:

```console
ubitofu init --dir network --url https://unifi.example.com
cd network
export UNIFI_API_KEY=...
tofu init
ubitofu doctor
ubitofu generate
```

- `init` writes `providers.tf`, `ubitofu.toml` and a `.gitignore` into an empty
  directory.
- `doctor` checks the configuration, OpenTofu, the provider, the connection and
  the login, and gives one fix for each thing that is wrong.
- `generate` writes everything it finds into `reconciled_new.tf`. Each object
  gets a `resource` block and an `import` block.

Then run `tofu plan`. It should import the objects and change nothing, except to
set a WiFi passphrase that the code reads from a variable. After `tofu apply`
they are in state.

## Pick up changes made in the UI

```console
ubitofu reconcile --dry-run   # show what would change
ubitofu reconcile             # write it
git diff
```

Commit the result before the next `tofu apply`, together with
`ubitofu.base.json`, where ubitofu remembers what it has captured.

To run this every hour and get pull requests, use
[the capture workflow](docs/capture.md) for GitHub and Forgejo Actions.

## What it cannot capture

ubitofu lists what it did not capture in `COVERAGE.md`, next to your code: types
and settings the provider does not manage, and anything it could not read. "In
sync" only ever means the part it covers.

It never writes a secret to a file. A new WiFi network's passphrase becomes a
variable, and ubitofu names the variable you have to set. If your key is not
allowed to see the passphrase, ubitofu leaves it out and says so.

If the controller fails to list one type of object, ubitofu captures the others.
It names the type and the error, removes none of its objects from your code, and
ends with exit code 3. A controller that cannot be reached, refuses the login or
cannot list its networks stops the run.

**USG gateways on UniFi Network 10.6:** version 10.6.111 answers 500 to every
request for the firewall policies once a USG is adopted. ubitofu then captures
everything except the firewall policies. If your state already has one,
`tofu plan` fails, and so does ubitofu. We saw this with an emulated USG, not a
real one.

If a run finds five or more deletions, or every object of one type deleted, it
removes none of them. Name the ones that are right with
`--allow-delete ADDRESS`, or raise `deletion_limit` in `ubitofu.toml`.

## Commands

```text
ubitofu init --url URL [--dir DIR]
ubitofu doctor
ubitofu generate
ubitofu reconcile [--dry-run [--plan FILE]] [--detailed-exitcode] [--allow-delete ADDRESS]...
```

`ubitofu COMMAND --help` lists the flags. `--format json` gives a report for
scripts, and `--output FILE` writes the report to a file.

| Exit code | Meaning |
| ---: | --- |
| 0 | Done |
| 1 | Something failed: the controller, OpenTofu, the disk, or a `doctor` check |
| 2 | Wrong usage or configuration |
| 3 | Something needs you. Other objects may have been captured. |
| 4 | Changes are waiting and nothing needs you. Only with `--dry-run --detailed-exitcode`. |

## Configuration

`ubitofu init` writes `ubitofu.toml`. Run ubitofu in the directory that holds
it, or name it with `--config`.

| Key | Meaning |
| --- | --- |
| `controller_url` | The controller's address, `https://HOST`. `http://` works only for this machine. |
| `site` | The site's name in the controller's URL, usually `default` |
| `api_key_source`, `api_key_ref` | `"env"` and the name of a variable, or `"op"` and a 1Password `op://` reference |
| `dialect`, `username`, `password_source`, `password_ref` | For a standalone controller, which has no API keys: `"classic"` and a login |
| `verify_tls`, `ca_bundle` | Turn off certificate checks, or name the CA file to trust |
| `workdir` | The OpenTofu module, if it is not in the current directory |
| `deletion_limit` | How many deletions in one run need your word |

The provider does not read this file. `init` leaves a comment in `providers.tf`
that says which variables it needs.

## Versions

ubitofu works with the [oddparts/unifi provider][provider] and says which
version it wants when yours is too old.
[This table](https://oddparts.dev/unifi#compatibility) lists the UniFi Network
and provider versions each release is tested with. ubitofu warns when your
controller runs another one.

## Coding agents

[`.claude/skills/unifi-tofu-reconcile-workflow`](.claude/skills/unifi-tofu-reconcile-workflow/SKILL.md)
teaches an agent to capture the network before and after it changes anything.
Copy the directory into `.claude/skills/` of your network's repository.

## Related projects

- [terraform-provider-unifi][provider], which applies the code
- [go-unifi](https://github.com/oddparts/go-unifi), the Go client under both
- [unifi-containers](https://github.com/oddparts/unifi-containers) and
  [unifi-emu](https://github.com/oddparts/unifi-emu), the controllers and
  devices it is tested with

[docs/testing.md](docs/testing.md) covers development.

## License

Licensed under GPL-3.0-or-later — see [LICENSE](LICENSE).

[provider]: https://github.com/oddparts/terraform-provider-unifi
