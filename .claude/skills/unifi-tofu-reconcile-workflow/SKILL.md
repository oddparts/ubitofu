---
name: unifi-tofu-reconcile-workflow
description: Use when working on a UniFi network kept as OpenTofu code with the oddparts/unifi provider and ubitofu, including before and after changing the network in any way (UI, API, MCP server or tofu apply), capturing UI or phone app changes, adopting an existing network, or reading a ubitofu report.
---

# Change a UniFi network that is kept as code

People change this network in the UniFi UI while you change it in code. Capture
before you start, so you do not undo their work, and after you finish, so yours
is in the code too.

ubitofu reads the controller and writes `.tf` files. It never writes to the
controller, applies, changes state or runs git.

## Every change

1. **Capture first.** Start from a clean git tree, in the directory with
   `ubitofu.toml`:

   ```console
   ubitofu doctor
   ubitofu reconcile
   git diff
   ```

   Commit what it wrote on its own, before your change, including
   `ubitofu.base.json` and `COVERAGE.md`. Exit code 3 means something needs a
   person: see below.
2. **Make the change in one place.** Prefer the code: edit it, run `tofu plan`,
   show the plan to the person, and apply only when they have agreed. If the
   change has to go through the UI or an API instead, make only that change.
3. **Capture again.**

   ```console
   ubitofu reconcile
   git diff
   tofu plan
   ```

   After a change in code, expect no change to the `.tf` files. Only
   `ubitofu.base.json` may be updated. A changed `.tf` file means the controller
   stored something else, or someone changed the network meanwhile. Show it. After a change in the UI, expect exactly that
   change in the diff. Either way the plan must propose nothing you cannot
   explain.
4. Commit, and tell the person what changed, by object name.

Never run `tofu apply` while a `reconcile` finding is unresolved. It would
overwrite a change someone made in UniFi.

`ubitofu reconcile --dry-run` shows the same report and writes nothing. Add
`--detailed-exitcode` to get exit code 4 when there is something to capture.

## When something needs a person

The report puts these items first, each with a "To do" line. Other objects are
still captured.

- **Both sides changed.** The report shows the code's value and UniFi's. Ask
  which one is right. Do not choose.
- **A secret.** ubitofu never writes a secret. It adds a variable and names it.
  Ask the person to set `TF_VAR_<name>`. Never ask for the value in the chat, and
  never put it in a file.
- **Deletions held.** ubitofu stops at five deletions in one run, or when every
  object of a type is gone. Show the list. Only after the person confirms, run
  again with `--allow-delete ADDRESS` for each one.
- **A type UniFi failed to list** (`listing_failed`). Everything else was
  captured. Say that this type was not checked. Do not remove its objects from the
  code, and run again later.
- **An edit it could not make**, because the value comes from an expression.
  Edit the code by hand so that it gives UniFi's value, and run again.

"Changed in UniFi, not in the code" items are for information. Offer to add the
setting to the code. Do not add it unasked.

## Start with a network that is not in code yet

```console
ubitofu init --dir network --url https://CONTROLLER
```

Then follow what it prints: `tofu init`, `ubitofu doctor`, `ubitofu generate`.
`generate` works only in a module without UniFi resources. After it, `tofu plan`
must show imports only: `0 to add, 0 to change, 0 to destroy`. If it shows more,
stop and show the person.

To add an object later, let the person create it in the UI and run
`ubitofu reconcile`, or write the resource and apply it. Both are fine. Do not
do both for the same object.

## Exit codes

| Code | Meaning | Do |
| ---: | --- | --- |
| 0 | done | read the diff |
| 1 | the controller, tofu or the disk failed | read the message. `ubitofu doctor` finds the cause |
| 2 | wrong usage or config | correct it |
| 3 | something needs a person | show the items. Other files may have changed |
| 4 | changes are waiting (`--dry-run --detailed-exitcode`) | run `reconcile` |

In a script, use `--format json` and read `outcome.items`: `severity`,
`reason_code`, `address`, `message` and `next`. Do not parse the text report.
`COVERAGE.md` lists what ubitofu does not check. Never tell the person that the
network is in sync without mentioning what is not covered.
