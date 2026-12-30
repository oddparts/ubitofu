# Capture UniFi changes automatically

`.github/workflows/capture.yml` is a reusable workflow for GitHub and Forgejo
Actions. On a schedule it runs `ubitofu reconcile`, pushes what was written to a
branch of its own, opens a pull request with the report in it and, if you turn
it on, merges the captures that need nobody. It only reads from UniFi and never
applies. It builds the Go ubitofu, which is not released yet, from the commit
you name.

## What the repository needs

- The module, with `ubitofu.toml`, a committed `.terraform.lock.hcl`, a remote
  state backend and a `.gitignore` that covers `.terraform/` and `.ubitofu/`.
  `ubitofu init` writes most of this.
- A view-only UniFi account or key.
- A secret `UNIFI_CAPTURE_ENV` of `NAME=value` lines, one value per line: the
  UniFi credential, every `TF_VAR_*` the module needs and the state backend's
  credentials.
- If `notify` needs a credential, one whose name starts with `NOTIFY_`, in that
  secret or in the job. The command gets no other variables but `UBITOFU_TITLE`,
  `UBITOFU_MESSAGE`, `UBITOFU_URL`, `PATH`, `HOME`, `TMPDIR`, `TZ` and those for
  the locale, the proxy and CA certificates.
- On GitHub, "Allow GitHub Actions to create and approve pull requests". Pull
  requests and merges made with the job's own token start no other workflows: if
  a merge should deploy, put another token in a secret `UNIFI_CAPTURE_TOKEN`.

`secrets: inherit` lets the workflow read every secret of your repository, so pin it
to a commit you have read. It uses these two and the job's own token.

## The capture

```yaml
name: unifi-capture
on:
  schedule:
    - cron: "17 * * * *"
  workflow_dispatch:
    inputs:
      allow-delete:
        type: string
        description: Addresses to release from the deletion limit

# The lock shared with the deploy workflow.
concurrency:
  group: unifi
  cancel-in-progress: false

permissions:
  contents: write
  pull-requests: write

jobs:
  capture:
    uses: oddparts/ubitofu/.github/workflows/capture.yml@COMMIT
    with:
      ubitofu-ref: COMMIT
      directory: network
      automerge: false
      allow-delete: ${{ inputs.allow-delete }}
      notify: curl -sf -d "$UBITOFU_TITLE $UBITOFU_URL" https://ntfy.example.test/unifi
    secrets: inherit
```

On Forgejo, name the workflow by URL and give the job no `runs-on`:
`uses: https://github.com/oddparts/ubitofu/.github/workflows/capture.yml@COMMIT`.

## The deploy

The deploy workflow takes the same `concurrency` group, asks before it applies
and reports afterwards. `gate` fails while UniFi holds a change the code does
not, or anything that needs you. It also fails when the commit being deployed is
no longer the tip of the base branch, because older code may lack a capture that
has merged since.

```yaml
concurrency:
  group: unifi
  cancel-in-progress: false

permissions:
  contents: write
  pull-requests: write

jobs:
  gate:
    uses: oddparts/ubitofu/.github/workflows/capture.yml@COMMIT
    with: { mode: gate, ubitofu-ref: COMMIT, directory: network }
    secrets: inherit
  apply:
    needs: gate
    # your own job that runs tofu apply; see below
  applied:
    needs: [gate, apply]
    if: always() && needs.gate.result == 'success'
    uses: oddparts/ubitofu/.github/workflows/capture.yml@COMMIT
    with:
      mode: applied
      apply-outcome: ${{ needs.apply.result == 'success' && 'success' || 'failure' }}
      ubitofu-ref: COMMIT
      directory: network
    secrets: inherit
```

UniFi can change again between the gate and the apply, for example while the
plan waits for approval. If your job applies a saved plan, check that file right
before it is used. The token needs to push to the repository:

```sh
tofu plan -out=tfplan
# approval, or anything else that takes time
UBITOFU_TOKEN=... ubitofu-capture gate --plan tfplan
tofu apply tfplan
```

This refuses when an object the plan changes is no longer as the plan found it,
when a new plan would write something else, or when the plan was made from other
configuration files than the ones checked out. It reads those from the plan
file, so it refuses an encrypted one.

A setting with `plantimestamp()` or `timestamp()` in it is another value in each
plan. The check refuses to apply a saved plan that writes one, and a capture made
while a plan would write one goes to review. Do not use them on UniFi objects.

An edit in UniFi to the same
setting in the seconds between this check and the write can still be lost, because
UniFi has no conditional write that we know of. A refusal here counts as a failed
apply, so the capture that follows waits for you.

A gate that passes pushes the branch `ubitofu/apply-failed`, so captures wait
for you until `applied` reports success and UniFi agrees with the code. That way
a job that dies during its apply is noticed. Always run `applied` after a gate
that passed. The gate refuses if it cannot push.

Do not run `tofu apply -refresh-only` or `tofu refresh` on the module. It puts a
UniFi change that is not captured yet into the state, where it looks like the
old value of a change you made in the code, and the next apply undoes it. Plan
with the default refresh instead, which keeps nothing.

The lock is only as good as the forge's concurrency groups. GitHub keeps one
waiting run per group and cancels an older one; add `queue: max` under
`concurrency` so that a capture cannot cancel a waiting deploy. Forgejo
documents its groups as best effort.

## When a capture waits for a person

Captures that can merge go to `ubitofu/auto`, the rest to `ubitofu/review`. A
capture goes to review when:

- the plan after it would do anything the plan before it did not, or would still
  change a captured setting;
- a new object needs a secret;
- it is the first since the controller, the provider or ubitofu changed
  (the first capture records them in `ubitofu.versions.json`);
- the plan after it would give a setting another value than the plan before it;
- the last apply failed, did not stick or was never confirmed, until one
  succeeds;
- the controller restarted within the last hour, or does not say when it did.

Items that need you but wrote nothing, such as a conflict, do not hold up other
captures; they are listed in the pull request and sent to `notify`. If you
commit to one of these branches, the recipe stops touching it: merge or delete
it to let captures continue. Closing a pull request does not reject a change,
and the next run proposes it again; change it in UniFi or in the code.

Merges are squash merges; set `merge-method` to `rebase` or `merge` if your
repository does not allow those. When `main` has required checks, the run that
opens the pull request leaves it, and the next run merges it once they pass. If
the forge still refuses then, you are told.

`require-status` names commit statuses that a capture needs whether or not
`main` requires them, one per line. A capture merges only when its newest commit
has each of them with the state `success`. While one is missing or pending the
capture waits and a later run merges it. If one failed, you are told once. On
GitHub these are commit statuses, not check runs, so the name of a workflow job
is never found; and in a private repository the job's own token cannot read
them, so set `UNIFI_CAPTURE_TOKEN`.

A capture is planned against one commit of `main` and is not merged if `main`
has moved since. No forge can check that in the merge itself, so a commit pushed
in that same second goes unseen. Automatic merging therefore needs `main`
protected with "require branches to be up to date" (GitHub) or "block merge if
pull request is outdated" (Forgejo).

A type that UniFi fails to list is such an item, and the rest is still captured.
While it lasts, `gate` refuses to apply, because nobody can tell whether those
objects have changed.

A run that finds five or more deletions, or every object of one type deleted,
removes none of them. `deletion_limit = 20` in `ubitofu.toml` changes the five.
Each of them then stays held until you release it or the object is back in UniFi,
even when fewer than five are left.

To release deletions, run the capture by hand with their addresses in
`allow-delete`. The release holds while that pull request stays open and UniFi
lists every type you manage. The same releases an object that UniFi deleted while
the code held a change to it that was not applied yet, which otherwise waits for
you; if the code changes again before the merge, that needs a new release.

No deletion is made while UniFi fails to list a type you manage, or while OpenTofu
misses an object that UniFi's list does not show as gone. Other changes are.
