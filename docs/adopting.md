# Adopt a network that people use

This guide brings a live UniFi network into OpenTofu code without changing the
network. Allow an hour. Until you apply something that is not an import, you can
stop at any step and nothing has to be undone.

If you have not used ubitofu before, [try it on a throwaway
controller](trial.md) first.

## What is read and what is written

| Command | On the controller | On your disk |
| --- | --- | --- |
| `ubitofu init` | nothing | `providers.tf`, `ubitofu.toml`, `.gitignore` |
| `tofu init` | nothing | `.terraform/`, `.terraform.lock.hcl` |
| `ubitofu doctor` | reads | nothing |
| `ubitofu generate`, `ubitofu reconcile` | reads | `.tf` files, `ubitofu.base.json`, `COVERAGE.md` |
| `tofu plan` | reads | nothing |
| `tofu apply` of imports only | reads | state |
| `tofu apply` of anything else | **writes** | state |

State holds secrets that the controller shows, such as WiFi passphrases. Do not
commit it. Keep it in a [backend](https://opentofu.org/docs/language/settings/backends/configuration/)
with access control, or turn on [state encryption](https://opentofu.org/docs/language/state/encryption/).

## 1. Take a backup

In UniFi Network, download a backup and keep it off the console. You should not
need it for this guide. You will want it the first time you apply a real change.

Write down the UniFi Network version too, and leave upgrades for another day.

## 2. Make a key that cannot write

With a view-only key, a mistake in this guide cannot change your network.

UniFi has no button for one. Only a super admin can create an API key, and only
for their own account. The key follows the account's role, so create the key
first and take the role away afterwards:

1. As the owner, add an admin for ubitofu alone, with a local login and the
   **Super Admin** role.
2. Log in as that admin and create an API key, under **Integrations**. Copy it.
   UniFi shows it once. **Do not use it yet.** A key that was used before the
   next step can keep its write access for some minutes.
3. As the owner, change that admin to **View Only** for UniFi Network, with no
   access to anything else.

Menu names differ between UniFi OS versions.

Then check that the key reads and does not write. This tries to create a
firewall group with a name that says what it is:

```sh
export UNIFI_API=https://unifi.example.com
export UNIFI_API_KEY=...
curl -sk -o /dev/null -w 'read: %{http_code}\n' -H "X-API-KEY: $UNIFI_API_KEY" \
  "$UNIFI_API/proxy/network/api/s/default/rest/networkconf"
curl -sk -o /dev/null -w 'write: %{http_code}\n' -H "X-API-KEY: $UNIFI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"name":"view-only-test","group_type":"address-group","group_members":["192.0.2.1"]}' \
  "$UNIFI_API/proxy/network/api/s/default/rest/firewallgroup"
```

It has to print `read: 200` and `write: 403`. If the write gives 200, delete the
`view-only-test` group, wait ten minutes and try again. If it still writes,
delete the key.

A permission set on the key itself is not enough. UniFi accepts a read-only
permission there, and on Network 11.1 the key could still write.

A standalone controller has no API keys. Give ubitofu a View Only account
instead: `ubitofu init --username NAME`, with the password in `UNIFI_PASSWORD`.

### What a view-only key does not see

UniFi hides some values from it: WiFi passphrases, private and shared VPN keys,
RADIUS and dynamic DNS passwords, and the device SSH settings. ubitofu leaves
those out of the code and says so in its report. A later apply that changes
something else on that WiFi network keeps its passphrase.

## 3. Capture the network

In an empty git repository:

```sh
ubitofu init --dir network --url "$UNIFI_API"
cd network
tofu init
ubitofu doctor
ubitofu generate
```

If the console has the certificate it came with, add `--insecure` to `init`. To
check the certificate instead, leave that out, set `ca_bundle = "FILE"` in
`ubitofu.toml` to the certificate that signed it, and make this machine trust the
same file for the provider, which does not read `ubitofu.toml`. On Linux,
`export SSL_CERT_FILE=FILE` does that for one shell.

`doctor` ends with `Every check passed.` or gives one fix for each thing that is
wrong. `generate` writes what it found to `reconciled_new.tf` and what it left
out to `COVERAGE.md`. Read both. A type listed in `COVERAGE.md` stays as it is in
UniFi, and OpenTofu does not know about it.

If you use a key that can see secrets, `generate` puts a variable in the code for
each WiFi passphrase and ends with exit code 3. Set the variables it names, from
your password manager. The first plan then also writes those passphrases.

## 4. Get to an empty plan

```sh
tofu plan
```

The last line must be `Plan: N to import, 0 to add, 0 to change, 0 to destroy.`
Do not apply anything else. If the plan would change an object:

- For another setting, see whether the code or UniFi has the value you want, and
  correct the code. If both look the same, please
  [report it](https://github.com/oddparts/terraform-provider-unifi/issues).
- To go on without that object, delete its `resource` and `import` blocks.

Then import, and check that nothing is left:

```sh
tofu apply
tofu plan
```

`No changes` means that the code describes everything it covers. Commit it, with
`ubitofu.base.json`, `COVERAGE.md` and `.terraform.lock.hcl`.

You can now rename resources and split the file. Use
[`moved` blocks](https://opentofu.org/docs/language/modules/develop/refactoring/)
so that OpenTofu knows an object under its new name.

To import by hand, one object at a time, follow the provider's
[import guide](https://github.com/oddparts/terraform-provider-unifi/blob/main/docs/guides/adopting-an-existing-network.md).

## 5. Keep capturing

Go on using the UI. After a change, or before you edit the code:

```sh
ubitofu reconcile
git diff
```

Commit what it wrote before the next `tofu apply`. An apply of old code undoes
what someone changed in UniFi.

When you trust it, let [the capture workflow](capture.md) do this every hour and
open pull requests.

## 6. Apply from code, when you are ready

You need a second key for this, from an admin that can write. Keep it apart from
the view-only one, and give it only to the step that runs `tofu apply`.

Start with one small change that you can see and undo, such as a network's
domain name. Read the plan. Apply it, then run `ubitofu reconcile`: it should
leave your `.tf` files alone.

## Back out

ubitofu leaves nothing on the controller. How to stop depends on how far you
came:

- **Before the import:** delete the directory.
- **After the import, everything:** delete the directory and the state. The
  network stays as it is. Do not run `tofu destroy`, which deletes the objects
  from UniFi.
- **After the import, one object:** delete its `resource` and `import` blocks and
  run `tofu state rm ADDRESS`. If you only delete the blocks, the next apply
  deletes the object from UniFi. `ubitofu reconcile` adds the object again, as a
  new one, so stop running it if you want to leave the object out.
- **After applying a change you regret:** revert the commit and apply again. Use
  the backup only if that does not work, because restoring it replaces every
  setting.

Last, delete the admin you made for ubitofu. Its key stops working with it.
